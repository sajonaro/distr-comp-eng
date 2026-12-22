package kube

import (
	"errors"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/config"
	"github.com/sajonaro/distr-comp-eng/internal/contract"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

func oneTask(t *testing.T, node, cluster string) spec.Task {
	t.Helper()
	raw := `{"cluster": {"data": {"host_path": "/dce-data"}` + cluster + `}, "nodes": [` + node + `]}`
	d, err := spec.Decode("x", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := spec.Expand(d)
	if err != nil {
		t.Fatal(err)
	}
	return tasks[0]
}

func manifest(t *testing.T, s config.Settings, task spec.Task, attempt int) corev1.PodSpec {
	t.Helper()
	job, err := JobManifest(s, "r1", task, attempt, nil)
	if err != nil {
		t.Fatal(err)
	}
	return job.Spec.Template.Spec
}

func TestJobIsOwnedByItsDagRunAndNeverRetriedByKubernetes(t *testing.T) {
	owner := &metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: "scr", UID: "u-1"}
	job, err := JobManifest(config.Defaults(), "r1", oneTask(t, `{"name": "a", "command": "true", "image": "img"}`, ""), 2, owner)
	if err != nil {
		t.Fatal(err)
	}
	if job.Name != "r1-a-a2" || *job.Spec.BackoffLimit != 0 || job.OwnerReferences[0].UID != "u-1" {
		t.Errorf("job: %s, backoffLimit %d, owners %v", job.Name, *job.Spec.BackoffLimit, job.OwnerReferences)
	}
}

func TestPodCarriesTheContractAndMounts(t *testing.T) {
	task := oneTask(t, `{"name": "a", "command": ["/run"], "image": "img", "params": {"n": 3, "mode": "fast"}}`,
		`, "mounts": {"share": {"claim": "win-share"}, "scratch": {"host_path": "/tmp/x", "read_only": false}}`)
	task.Inputs = []contract.Input{{Task: "sim-0", Dir: "r1/sim-0/attempt-2"}}
	pod := manifest(t, config.Defaults(), task, 3)
	c := pod.Containers[0]
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	if env["DCE_OUT"] != "/dce/out" || env["DCE_IN_SIM_0"] != "/dce/data/r1/sim-0/attempt-2" ||
		env["DCE_PARAM_N"] != "3" || env["DCE_PARAM_MODE"] != "fast" || env["DCE_DEVICE"] != "cpu" {
		t.Errorf("env: %v", env)
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range c.VolumeMounts {
		mounts[m.MountPath] = m
	}
	if !mounts["/dce/data"].ReadOnly || mounts["/dce/out"].SubPath != "r1/a/attempt-3" {
		t.Errorf("data mounts: %v", mounts)
	}
	if !mounts["/dce/mnt/share"].ReadOnly || mounts["/dce/mnt/scratch"].ReadOnly {
		t.Errorf("cluster mounts must be read-only unless said otherwise: %v", mounts)
	}
	if pod.Volumes[0].HostPath.Path != "/dce-data" || pod.Volumes[2].PersistentVolumeClaim.ClaimName != "win-share" {
		t.Errorf("volumes: %v", pod.Volumes)
	}
}

func TestGPUTaskAsksForGPUsAndGPUNodes(t *testing.T) {
	s := config.Defaults()
	s.GPU = config.GPU{Resource: "nvidia.com/gpu", NodeSelector: map[string]string{"gpu": "yes"}, RuntimeClass: "nvidia"}
	pod := manifest(t, s, oneTask(t, `{"name": "a", "command": "true", "image": "img", "device": "gpu", "gpus": 2, "cpu": "1"}`, ""), 1)
	limits := pod.Containers[0].Resources.Limits
	if limits.Cpu().String() != "1" || limits.Name("nvidia.com/gpu", "").Value() != 2 {
		t.Errorf("limits: %v", limits)
	}
	if _, ok := pod.Containers[0].Resources.Requests["nvidia.com/gpu"]; ok {
		t.Error("GPUs are extended resources: limits only")
	}
	if pod.NodeSelector["gpu"] != "yes" || *pod.RuntimeClassName != "nvidia" {
		t.Errorf("placement: %v %v", pod.NodeSelector, pod.RuntimeClassName)
	}
	cpu := manifest(t, s, oneTask(t, `{"name": "a", "command": "true", "image": "img"}`, ""), 1)
	if cpu.NodeSelector != nil || cpu.RuntimeClassName != nil {
		t.Error("a CPU task has no GPU placement")
	}
}

func TestImageComesFromNodeClusterOrDefaultAndCanBeRewritten(t *testing.T) {
	s := config.Defaults()
	s.ImageRewrite = map[string]string{"dce-": "registry:5000/dce/dce-"}
	if img := manifest(t, s, oneTask(t, `{"name": "a", "command": "true", "image": "dce-actuarial:dev"}`, ""), 1).Containers[0].Image; img != "registry:5000/dce/dce-actuarial:dev" {
		t.Errorf("rewritten image: %s", img)
	}
	noImage := oneTask(t, `{"name": "a", "command": "true"}`, "")
	if _, err := JobManifest(s, "r1", noImage, 1, nil); err == nil || !strings.Contains(err.Error(), "no image") {
		t.Errorf("want a no-image error, got %v", err)
	}
	s.DefaultImage = "base:1"
	if img := manifest(t, s, noImage, 1).Containers[0].Image; img != "base:1" {
		t.Errorf("default image: %s", img)
	}
}

func TestNoDataVolumeIsAnError(t *testing.T) {
	d, _ := spec.Decode("x", []byte(`{"nodes": [{"name": "a", "command": "true", "image": "img"}]}`))
	tasks, _ := spec.Expand(d)
	if _, err := JobManifest(config.Defaults(), "r1", tasks[0], 1, nil); err == nil || !strings.Contains(err.Error(), "data volume") {
		t.Errorf("want a data volume error, got %v", err)
	}
}

func TestRunIDIsShortStableAndPerUID(t *testing.T) {
	a := RunID("0b6c4f1e-aaaa")
	if a != RunID("0b6c4f1e-aaaa") || len(a) != 13 || a[0] != 'r' || a == RunID("0b6c4f1e-bbbb") {
		t.Errorf("RunID: %s", a)
	}
}

func dagRun(name, specJSON string) *DagRun {
	dr := &DagRun{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := yaml.Unmarshal([]byte(specJSON), &dr.Spec); err != nil {
		panic(err)
	}
	return dr
}

func TestDagFromAppliesTheDriverDefaults(t *testing.T) {
	s := config.Defaults()
	s.Data = &spec.Volume{HostPath: "/dce-data"}
	d, err := DagFrom(dagRun("scr-1", `{"cancel": false, "nodes": [{"name": "a", "command": "true", "image": "img"}]}`), s)
	if err != nil || d.Name != "scr-1" || d.Cluster.Data.HostPath != "/dce-data" {
		t.Errorf("dag %+v, err %v", d, err)
	}
	_, err = DagFrom(dagRun("x", `{"nodes": [{"name": "a", "command": "true", "deps": ["z"]}]}`), s)
	if err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("want an unknown-dep error, got %v", err)
	}
	_, err = DagFrom(dagRun("x", `{"nodes": [{"name": "a", "command": "true"}]}`), s)
	if err == nil || !strings.Contains(err.Error(), "no image for a") {
		t.Errorf("want a no-image error, got %v", err)
	}
	_, err = DagFrom(dagRun("x", `{"nodes": [{"name": "a", "command": "true", "image": "img"}]}`), config.Defaults())
	if err == nil || !strings.Contains(err.Error(), "DCE_DATA") {
		t.Errorf("want a data volume error, got %v", err)
	}
}

func TestStatusCondensesTheRunView(t *testing.T) {
	v := api.RunView{
		RunID: "r123456", Phase: api.RunSucceeded,
		CreatedAt: time.UnixMilli(1_700_000_000_000), UpdatedAt: time.UnixMilli(1_700_000_060_000),
		Result: &api.Result{Sinks: []string{"report"}, Outputs: map[string]string{"load": "r/load/attempt-1", "report": "r/report/attempt-2"}},
		Tasks: []api.TaskView{
			{Name: "load", State: api.TaskSucceeded, Device: "cpu", TaskState: api.TaskState{Phase: api.TaskSucceeded, Attempts: make([]api.Attempt, 1), Dir: "r/load/attempt-1"}},
			{Name: "report", State: api.TaskSucceeded, Device: "gpu", TaskState: api.TaskState{Phase: api.TaskSucceeded, Attempts: make([]api.Attempt, 2), Dir: "r/report/attempt-2"}},
		},
	}
	st := StatusOf(v)
	if st.Phase != api.RunSucceeded || st.Progress != "2/2" || st.RunID != "r123456" || st.Message != "" {
		t.Errorf("status: %+v", st)
	}
	if st.Tasks["report"] != (TaskStatus{Phase: api.TaskSucceeded, Device: "gpu", Attempt: 2, Dir: "r/report/attempt-2"}) {
		t.Errorf("report: %+v", st.Tasks["report"])
	}
	if !maps.Equal(st.Outputs, map[string]string{"report": "r/report/attempt-2"}) || !strings.HasPrefix(st.FinishedAt, "2023-11-14") {
		t.Errorf("outputs %v, finished %s", st.Outputs, st.FinishedAt)
	}
	if !sameStatus(st, StatusOf(v)) || sameStatus(st, DagRunStatus{}) {
		t.Error("sameStatus")
	}
}

func TestSettledDagRunsAreLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		phase  api.RunPhase
		cancel bool
		want   bool
	}{
		{"", false, false}, {api.RunRunning, false, false},
		{api.RunSucceeded, false, true}, {api.RunFailed, false, true},
		{api.RunCancelled, true, true}, {api.RunCancelled, false, false}, // cancel false again: resume
	} {
		dr := &DagRun{Spec: DagRunSpec{Cancel: tc.cancel}, Status: DagRunStatus{Phase: tc.phase}}
		if got := Settled(dr); got != tc.want {
			t.Errorf("Settled(phase %q, cancel %v) = %v", tc.phase, tc.cancel, got)
		}
	}
}

func TestTruncateKeepsWholeCharacters(t *testing.T) {
	if got := truncate("ab€", 3); got != "ab" {
		t.Errorf("truncate = %q", got)
	}
}

func TestGPUDagsNeedGPUPods(t *testing.T) {
	s := config.Defaults()
	s.Data, s.MaxGPUPods = &spec.Volume{HostPath: "/d"}, 0
	_, err := DagFrom(dagRun("x", `{"nodes": [{"name": "a", "command": "true", "image": "i", "device": "gpu"}]}`), s)
	if err == nil || !strings.Contains(err.Error(), "DCE_MAX_GPU_PODS") {
		t.Errorf("want a GPU error, got %v", err)
	}
}

func TestOneLine(t *testing.T) {
	if got := OneLine(errors.Join(errors.New("a"), errors.New("b"))); got != "a; b" {
		t.Errorf("OneLine = %q", got)
	}
}

// The CRD must describe exactly the spec the driver reads: a field missing from the CRD is
// dropped by the API server, an extra one is never used.
func TestCRDMatchesTheTypes(t *testing.T) {
	b, err := os.ReadFile("../../deploy/chart/crds/dagruns.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := yaml.Unmarshal(b, &crd); err != nil {
		t.Fatal(err)
	}
	root := dig(crd, "spec", "versions", 0, "schema", "openAPIV3Schema", "properties")
	specProps := dig(root, "spec", "properties")
	cluster := dig(specProps, "cluster", "properties")
	for name, tc := range map[string]struct {
		schema any
		typ    any
	}{
		"spec":     {specProps, DagRunSpec{}},
		"cluster":  {cluster, spec.Cluster{}},
		"defaults": {dig(cluster, "defaults", "properties"), spec.Defaults{}},
		"data":     {dig(cluster, "data", "properties"), spec.Volume{}},
		"mounts":   {dig(cluster, "mounts", "additionalProperties", "properties"), spec.Volume{}},
		"node":     {dig(specProps, "nodes", "items", "properties"), spec.Node{}},
		"status":   {dig(root, "status", "properties"), DagRunStatus{}},
		"task":     {dig(root, "status", "properties", "tasks", "additionalProperties", "properties"), TaskStatus{}},
	} {
		got := slices.Sorted(maps.Keys(tc.schema.(map[string]any)))
		if want := jsonFields(tc.typ); !slices.Equal(got, want) {
			t.Errorf("%s: CRD has %v, Go has %v", name, got, want)
		}
	}
}

func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			v = v.(map[string]any)[k]
		case int:
			v = v.([]any)[k]
		}
	}
	return v
}

func jsonFields(v any) []string {
	var names []string
	typ := reflect.TypeOf(v)
	for i := range typ.NumField() {
		if name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}
