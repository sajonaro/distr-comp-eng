package kube

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	typedbatchv1 "k8s.io/client-go/kubernetes/typed/batch/v1"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/config"
	"github.com/sajonaro/distr-comp-eng/internal/contract"
	"github.com/sajonaro/distr-comp-eng/internal/engine"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// Labels on every Job and pod of a task attempt.
const (
	labelManagedBy = "app.kubernetes.io/managed-by"
	labelRun       = "dce/run"
	labelTask      = "dce/task"
	labelAttempt   = "dce/attempt"
	labelDevice    = "dce/device"
)

const logTailLines = 8

// errJobDeleting: a Job of the attempt's name is still being deleted; Launch is retried.
var errJobDeleting = errors.New("the previous job of this attempt is still being deleted")

// JobName is the deterministic name of an attempt's Job. After a crash between creating a
// Job and recording it, the replayed launch finds the same name and adopts the Job.
func JobName(runID, task string, attempt int) string {
	return fmt.Sprintf("%s-%s-a%d", runID, task, attempt)
}

// JobExecutor runs each task attempt as one Kubernetes Job, owned by the run's DagRun
// (it implements engine.Executor).
//
//   - Nothing lives only in the driver: after a crash it reads Job status again. Pods keep
//     computing while the driver is down.
//   - Deleting a DagRun makes the garbage collector delete its Jobs, even one created a
//     moment later with the dead owner's uid.
//   - Cancel (spec.cancel) is closed against the race with a check on both sides of create:
//     see Launch.
//   - A Job that disappears before it ends (stopped by a cancel, removed by its TTL while
//     the driver was down) is reported as engine.Lost, and the engine launches it again.
type JobExecutor struct {
	jobs     typedbatchv1.JobInterface
	pods     typedcorev1.PodInterface
	dagRuns  *DagRuns
	settings config.Settings
	log      *slog.Logger
}

// NewJobExecutor runs Jobs in the settings' namespace.
func NewJobExecutor(core kubernetes.Interface, dagRuns *DagRuns, s config.Settings, log *slog.Logger) *JobExecutor {
	return &JobExecutor{
		jobs:     core.BatchV1().Jobs(s.Namespace),
		pods:     core.CoreV1().Pods(s.Namespace),
		dagRuns:  dagRuns,
		settings: s,
		log:      log,
	}
}

// Launch creates the attempt's Job, checking the DagRun on both sides of create. Cancel sets
// spec.cancel (A), then deletes the run's Jobs (B). If A lands before the second check, the
// Job is deleted here; if after, the Job already existed when B ran, so B deletes it.
// Either way no Job survives a cancel.
func (x *JobExecutor) Launch(ctx context.Context, runID string, t spec.Task, attempt int) (engine.Launched, error) {
	block, owner, err := x.dagRuns.Gate(ctx, t.Run, runID)
	if err != nil || block != "" {
		return engine.Launched{Blocked: block}, err
	}
	job, err := JobManifest(x.settings, runID, t, attempt, owner)
	if err != nil {
		return engine.Launched{}, err
	}
	if err := x.create(ctx, job); err != nil {
		return engine.Launched{}, err
	}
	block, _, err = x.dagRuns.Gate(ctx, t.Run, runID)
	if err != nil { // the retried launch checks again
		return engine.Launched{}, err
	}
	if block != "" {
		return engine.Launched{Blocked: block}, x.deleteJob(ctx, job.Name)
	}
	return engine.Launched{Job: job.Name}, nil
}

// create creates the Job, or adopts the one of that name a crashed driver created.
func (x *JobExecutor) create(ctx context.Context, job *batchv1.Job) error {
	_, err := x.jobs.Create(ctx, job, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	existing, err := x.jobs.Get(ctx, job.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if existing.DeletionTimestamp != nil {
		return errJobDeleting
	}
	return nil
}

// Wait polls the Job until it ends. An API error is retried at the next poll: a Job outlives
// any API server hiccup, and only ctx ends the wait early.
func (x *JobExecutor) Wait(ctx context.Context, job string) (api.Outcome, error) {
	tick := time.NewTicker(x.settings.Poll)
	defer tick.Stop()
	for {
		outcome, done, err := x.outcome(ctx, job)
		switch {
		case done:
			return outcome, nil
		case err != nil:
			x.log.Warn("read job", "job", job, "err", err)
		}
		select {
		case <-ctx.Done():
			return api.Outcome{}, ctx.Err()
		case <-tick.C:
		}
	}
}

// StopRun deletes every Job of a run, and their pods.
func (x *JobExecutor) StopRun(ctx context.Context, runID string) error {
	return x.jobs.DeleteCollection(ctx, background(), metav1.ListOptions{LabelSelector: labelRun + "=" + runID})
}

func (x *JobExecutor) deleteJob(ctx context.Context, name string) error {
	if err := x.jobs.Delete(ctx, name, background()); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func background() metav1.DeleteOptions {
	return metav1.DeleteOptions{PropagationPolicy: new(metav1.DeletePropagationBackground)}
}

// outcome is how the Job ended; done is false while it runs.
func (x *JobExecutor) outcome(ctx context.Context, name string) (api.Outcome, bool, error) {
	job, err := x.jobs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return api.Outcome{Phase: engine.Lost, Reason: "JobDeleted", Message: "the job disappeared"}, true, nil
	}
	if err != nil {
		return api.Outcome{}, false, err
	}
	st := job.Status
	o := api.Outcome{Started: timestamp(st.StartTime), Finished: timestamp(st.CompletionTime)}
	for _, c := range st.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			o.Phase = api.TaskSucceeded
			return o, true, nil
		case batchv1.JobFailed: // DeadlineExceeded, BackoffLimitExceeded ...
			o.Phase, o.Reason, o.Message = api.TaskFailed, c.Reason, c.Message
			x.explainFailure(ctx, name, &o)
			return o, true, nil
		}
	}
	return o, false, nil
}

// explainFailure adds why the pod died to o: exit code, OOMKilled, Evicted, the log tail.
// It is detail for users, so what cannot be read is left out.
func (x *JobExecutor) explainFailure(ctx context.Context, job string, o *api.Outcome) {
	pods, err := x.pods.List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job})
	if err != nil || len(pods.Items) == 0 {
		return
	}
	pod := slices.MaxFunc(pods.Items, func(a, b corev1.Pod) int {
		return a.CreationTimestamp.Compare(b.CreationTimestamp.Time)
	})
	o.Pod, o.PodPhase, o.PodReason = pod.Name, string(pod.Status.Phase), pod.Status.Reason
	for _, cs := range pod.Status.ContainerStatuses {
		term := cs.State.Terminated
		if term == nil {
			term = cs.LastTerminationState.Terminated
		}
		if term != nil {
			o.ExitCode, o.ContainerReason = new(term.ExitCode), term.Reason
		}
	}
	logs, err := x.pods.GetLogs(pod.Name, &corev1.PodLogOptions{TailLines: new(int64(logTailLines))}).DoRaw(ctx)
	if err == nil {
		o.LogTail = strings.Split(strings.TrimRight(string(logs), "\n"), "\n")
	}
}

func timestamp(t *metav1.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// JobManifest is the Job of one attempt: the task contract (package contract) plus
// resources, volumes and GPU placement.
func JobManifest(s config.Settings, runID string, t spec.Task, attempt int, owner *metav1.OwnerReference) (*batchv1.Job, error) {
	if t.Data == nil {
		return nil, errors.New("no data volume: set cluster.data or the driver's DCE_DATA")
	}
	image := s.Image(t.Image)
	if image == "" {
		return nil, fmt.Errorf("task %s: no image (set the node's image, cluster.image or DCE_DEFAULT_IMAGE)", t.Name)
	}
	env, err := contract.Env(contract.Call{
		RunID: runID, RunName: cmp.Or(t.Run, runID), Task: t.Name, Attempt: attempt,
		Device: string(t.Device), Params: t.Params, Inputs: t.Inputs,
	})
	if err != nil {
		return nil, err
	}
	res, err := resources(s, t)
	if err != nil {
		return nil, err
	}
	volumes, mounts := volumes(runID, t, attempt)
	pod := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		AutomountServiceAccountToken: new(false), // task code gets no Kubernetes API access
		Volumes:                      volumes,
		Containers: []corev1.Container{{
			Name:            "task",
			Image:           image,
			ImagePullPolicy: s.PullPolicy,
			Command:         t.Command,
			Env:             envVars(env),
			Resources:       res,
			VolumeMounts:    mounts,
		}},
	}
	if t.Device == spec.GPU {
		pod.NodeSelector, pod.Tolerations = s.GPU.NodeSelector, s.GPU.Tolerations
		if s.GPU.RuntimeClass != "" {
			pod.RuntimeClassName = new(s.GPU.RuntimeClass)
		}
	}
	labels := map[string]string{
		labelManagedBy: "dce", labelRun: runID, labelTask: t.Name,
		labelAttempt: strconv.Itoa(attempt), labelDevice: string(t.Device),
	}
	job := &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: JobName(runID, t.Name, attempt), Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32(0)), // one pod per Job: the engine decides on retries
			ActiveDeadlineSeconds:   new(int64(t.TimeoutS)),
			TTLSecondsAfterFinished: new(int32(s.JobTTL.Seconds())),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(labels)},
				Spec:       pod,
			},
		},
	}
	if owner != nil {
		job.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	return job, nil
}

// resources: requests == limits, so a task gets exactly what it asked for and memory overuse
// is a visible OOMKilled rather than a noisy neighbour. GPUs are extended resources: limits only.
func resources(s config.Settings, t spec.Task) (corev1.ResourceRequirements, error) {
	req := corev1.ResourceList{}
	for _, r := range []struct {
		name  corev1.ResourceName
		value string
	}{{corev1.ResourceCPU, t.CPU}, {corev1.ResourceMemory, t.Memory}} {
		if r.value == "" {
			continue
		}
		q, err := resource.ParseQuantity(r.value)
		if err != nil {
			return corev1.ResourceRequirements{}, fmt.Errorf("task %s %s: %w", t.Name, r.name, err)
		}
		req[r.name] = q
	}
	limits := req.DeepCopy()
	if t.Device == spec.GPU {
		limits[corev1.ResourceName(s.GPU.Resource)] = *resource.NewQuantity(int64(t.GPUs), resource.DecimalSI)
	}
	return corev1.ResourceRequirements{Requests: req, Limits: limits}, nil
}

// volumes: the data volume twice (all of it read-only, this attempt's directory writable),
// plus every cluster mount. The kubelet creates the subPath directory before the container starts.
func volumes(runID string, t spec.Task, attempt int) ([]corev1.Volume, []corev1.VolumeMount) {
	vols := []corev1.Volume{{Name: "data", VolumeSource: source(*t.Data)}}
	mounts := []corev1.VolumeMount{
		{Name: "data", MountPath: contract.DataDir, ReadOnly: true},
		{Name: "data", MountPath: contract.OutDir, SubPath: contract.AttemptDir(runID, t.Name, attempt)},
	}
	for _, name := range slices.Sorted(maps.Keys(t.Mounts)) {
		v := t.Mounts[name]
		vols = append(vols, corev1.Volume{Name: "mnt-" + name, VolumeSource: source(v)})
		mounts = append(mounts, corev1.VolumeMount{
			Name: "mnt-" + name, MountPath: contract.MountsDir + "/" + name, ReadOnly: !v.Writable(),
		})
	}
	return vols, mounts
}

func source(v spec.Volume) corev1.VolumeSource {
	if v.HostPath != "" {
		return corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
			Path: v.HostPath, Type: new(corev1.HostPathDirectoryOrCreate),
		}}
	}
	return corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: v.Claim}}
}

func envVars(vars []contract.Var) []corev1.EnvVar {
	env := make([]corev1.EnvVar, len(vars))
	for i, v := range vars {
		env[i] = corev1.EnvVar{Name: v.Name, Value: v.Value}
	}
	return env
}
