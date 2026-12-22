// Package kube is DCE on Kubernetes: DagRun objects, the controller that turns them into
// runs, and the executor that runs each task attempt as a Job.
package kube

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/engine"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// The DagRun custom resource (deploy/chart/crds/dagruns.yaml).
var dagRunsResource = schema.GroupVersionResource{Group: "dce.dev", Version: "v1alpha1", Resource: "dagruns"}

const (
	apiVersion = "dce.dev/v1alpha1"
	kind       = "DagRun"
)

// DagRun is a run as a Kubernetes object.
type DagRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              DagRunSpec   `json:"spec"`
	Status            DagRunStatus `json:"status,omitzero"`
}

// DagRunSpec is what a DagRun asks for: a DAG, and whether it is cancelled.
type DagRunSpec struct {
	Cancel  bool         `json:"cancel,omitempty"`
	Cluster spec.Cluster `json:"cluster,omitzero"`
	Nodes   []spec.Node  `json:"nodes"`
}

// DagRunStatus is the run's progress, written by the controller.
type DagRunStatus struct {
	RunID      string                `json:"runId,omitempty"`
	Phase      api.RunPhase          `json:"phase,omitempty"`
	Progress   string                `json:"progress,omitempty"`
	Message    string                `json:"message,omitempty"`
	StartedAt  string                `json:"startedAt,omitempty"`
	FinishedAt string                `json:"finishedAt,omitempty"`
	Tasks      map[string]TaskStatus `json:"tasks,omitempty"`
	Outputs    map[string]string     `json:"outputs,omitempty"`
}

// TaskStatus is one task in a DagRunStatus.
type TaskStatus struct {
	Phase   api.TaskPhase `json:"phase"`
	Device  string        `json:"device"`
	Attempt int           `json:"attempt,omitempty"`
	Dir     string        `json:"dir,omitempty"`
}

// RunID is the short run id of a DagRun, derived from its uid: it names the run's Jobs and
// workflows. A DagRun deleted and created again under the same name gets a new uid, hence
// a fresh run.
func RunID(uid types.UID) string {
	sum := sha256.Sum256([]byte(uid))
	return "r" + hex.EncodeToString(sum[:6]) // 48 bits: no collisions in practice
}

// DagRuns reads and writes the DagRuns of one namespace.
type DagRuns struct {
	res    dynamic.ResourceInterface
	events typedcorev1.EventInterface
	ns     string
}

// NewDagRuns works on the DagRuns of namespace ns.
func NewDagRuns(dyn dynamic.Interface, core kubernetes.Interface, ns string) *DagRuns {
	return &DagRuns{res: dyn.Resource(dagRunsResource).Namespace(ns), events: core.CoreV1().Events(ns), ns: ns}
}

// List returns every DagRun.
func (c *DagRuns) List(ctx context.Context) ([]DagRun, error) {
	list, err := c.res.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	runs := make([]DagRun, len(list.Items))
	for i := range list.Items {
		if err := fromUnstructured(&list.Items[i], &runs[i]); err != nil {
			return nil, err
		}
	}
	return runs, nil
}

// Get returns a DagRun, or nil if there is none of that name.
func (c *DagRuns) Get(ctx context.Context, name string) (*DagRun, error) {
	u, err := c.res.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dr DagRun
	return &dr, fromUnstructured(u, &dr)
}

// Create creates a DagRun from the spec of a manifest.
func (c *DagRuns) Create(ctx context.Context, name string, rawSpec json.RawMessage) error {
	var s map[string]any
	if err := json.Unmarshal(rawSpec, &s); err != nil {
		return err
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name}, "spec": s,
	}}
	_, err := c.res.Create(ctx, u, metav1.CreateOptions{})
	return err
}

// SetCancel sets spec.cancel: true cancels the run, false again resumes it.
func (c *DagRuns) SetCancel(ctx context.Context, name string, cancel bool) error {
	return c.patch(ctx, name, map[string]any{"spec": map[string]any{"cancel": cancel}})
}

// SetStatus writes the status. A DagRun deleted meanwhile is no error.
func (c *DagRuns) SetStatus(ctx context.Context, name string, st DagRunStatus) error {
	return c.patch(ctx, name, map[string]any{"status": st}, "status")
}

func (c *DagRuns) patch(ctx context.Context, name string, body any, subresource ...string) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	_, err = c.res.Patch(ctx, name, types.MergePatchType, b, metav1.PatchOptions{}, subresource...)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Watch reports changes to any DagRun, for up to timeout.
func (c *DagRuns) Watch(ctx context.Context, timeout time.Duration) (watch.Interface, error) {
	return c.res.Watch(ctx, metav1.ListOptions{TimeoutSeconds: new(int64(timeout.Seconds()))})
}

// Record adds a Kubernetes Event to a DagRun: its history in `kubectl describe dagrun`.
func (c *DagRuns) Record(ctx context.Context, dr *DagRun, reason, message string, warning bool) error {
	now := metav1.Now()
	typ := corev1.EventTypeNormal
	if warning {
		typ = corev1.EventTypeWarning
	}
	_, err := c.events.Create(ctx, &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s.%x", dr.Name, now.UnixNano())},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: apiVersion, Kind: kind, Name: dr.Name, Namespace: c.ns, UID: dr.UID,
		},
		Reason: reason, Message: truncate(message, 1024), Type: typ,
		Source:         corev1.EventSource{Component: "dce-driver"},
		FirstTimestamp: now, LastTimestamp: now, Count: 1,
	}, metav1.CreateOptions{})
	return err
}

// Gate tells whether run runID may start pods now: yes with an owner reference to its
// DagRun, or a Block while the DagRun is cancelled, deleted or being deleted. A DagRun of
// the same name created again is another run: for this one, it is gone.
func (c *DagRuns) Gate(ctx context.Context, name, runID string) (engine.Block, *metav1.OwnerReference, error) {
	dr, err := c.Get(ctx, name)
	switch {
	case err != nil:
		return "", nil, err
	case dr == nil || dr.DeletionTimestamp != nil || RunID(dr.UID) != runID:
		return engine.BlockGone, nil, nil
	case dr.Spec.Cancel:
		return engine.BlockCancelled, nil, nil
	}
	return "", &metav1.OwnerReference{
		APIVersion: apiVersion, Kind: kind, Name: dr.Name, UID: dr.UID, BlockOwnerDeletion: new(false),
	}, nil
}

func fromUnstructured(u *unstructured.Unstructured, dr *DagRun) error {
	b, err := u.MarshalJSON()
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, dr); err != nil {
		return fmt.Errorf("DagRun %s: %w", u.GetName(), err)
	}
	return nil
}

// truncate cuts s to at most n bytes, on a character boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
