package kube

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/config"
	"github.com/sajonaro/distr-comp-eng/internal/engine"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// fakeRuns is the engine as the controller sees it: phases it is told, and calls it records.
type fakeRuns struct {
	phases map[string]api.RunPhase
	calls  []string
}

func (f *fakeRuns) Start(runID, _ string, _ spec.Dag) error {
	f.calls = append(f.calls, "start "+runID)
	f.phases[runID] = api.RunPending
	return nil
}
func (f *fakeRuns) Phase(runID string) (api.RunPhase, error) { return f.phases[runID], nil }
func (f *fakeRuns) Cancel(_ context.Context, runID string) error {
	f.calls = append(f.calls, "cancel "+runID)
	f.phases[runID] = api.RunCancelled
	return nil
}
func (f *fakeRuns) Resume(runID string) error {
	f.calls = append(f.calls, "resume "+runID)
	f.phases[runID] = api.RunRunning
	return nil
}
func (f *fakeRuns) View(runID string) (api.RunView, error) {
	return api.RunView{RunID: runID, Phase: f.phases[runID]}, nil
}
func (f *fakeRuns) ActiveIDs() ([]string, error) {
	var ids []string
	for id, p := range f.phases {
		if p == api.RunPending || p == api.RunRunning {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

type fixture struct {
	ctl     *Controller
	runs    *fakeRuns
	dagRuns *DagRuns
	core    *kubefake.Clientset
}

func newFixture(t *testing.T, objects ...*DagRun) fixture {
	t.Helper()
	var objs []runtime.Object
	for _, dr := range objects {
		dr.APIVersion, dr.Kind, dr.Namespace = apiVersion, kind, "dce"
		b, _ := json.Marshal(dr)
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(b); err != nil {
			t.Fatal(err)
		}
		objs = append(objs, u)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{dagRunsResource: "DagRunList"}, objs...)
	core := kubefake.NewClientset()
	s := config.Defaults()
	s.Data = &spec.Volume{HostPath: "/d"}
	dagRuns := NewDagRuns(dyn, core, "dce")
	runs := &fakeRuns{phases: map[string]api.RunPhase{}}
	ctl := NewController(runs, dagRuns, s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return fixture{ctl: ctl, runs: runs, dagRuns: dagRuns, core: core}
}

func (f fixture) pass(t *testing.T) {
	t.Helper()
	if err := f.ctl.reconcileAll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) get(t *testing.T, name string) *DagRun {
	t.Helper()
	dr, err := f.dagRuns.Get(context.Background(), name)
	if err != nil || dr == nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return dr
}

func (f fixture) events(t *testing.T) []string {
	t.Helper()
	list, err := f.core.CoreV1().Events("dce").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, e := range list.Items {
		reasons = append(reasons, e.Reason)
	}
	slices.Sort(reasons)
	return reasons
}

func newDagRun(name, uid, specJSON string) *DagRun {
	dr := dagRun(name, specJSON)
	dr.UID = types.UID(uid)
	return dr
}

const goodSpec = `{"nodes": [{"name": "a", "command": "true", "image": "img"}]}`

func TestANewDagRunStartsAndARejectedOneFails(t *testing.T) {
	f := newFixture(t, newDagRun("good", "u1", goodSpec), newDagRun("bad", "u2", `{"nodes": [{"name": "a", "command": "true"}]}`))
	f.pass(t)
	if !slices.Equal(f.runs.calls, []string{"start " + RunID("u1")}) {
		t.Errorf("calls: %v", f.runs.calls)
	}
	if st := f.get(t, "good").Status; st.Phase != api.RunPending || st.RunID != RunID("u1") {
		t.Errorf("good status: %+v", st)
	}
	if st := f.get(t, "bad").Status; st.Phase != api.RunFailed || st.Message == "" {
		t.Errorf("bad status: %+v", st)
	}
	if got := f.events(t); !slices.Equal(got, []string{"Rejected", "Started"}) {
		t.Errorf("events: %v", got)
	}
	f.pass(t) // a settled, rejected DagRun is left alone
	if len(f.runs.calls) != 1 {
		t.Errorf("calls after a second pass: %v", f.runs.calls)
	}
}

func TestCancelResumeAndDelete(t *testing.T) {
	f := newFixture(t, newDagRun("scr", "u1", goodSpec))
	id := RunID("u1")
	f.pass(t)
	f.runs.phases[id] = api.RunRunning
	ctx := context.Background()

	if err := f.dagRuns.SetCancel(ctx, "scr", true); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	f.pass(t) // reports the cancelled phase
	if st := f.get(t, "scr").Status; !slices.Contains(f.runs.calls, "cancel "+id) || st.Phase != api.RunCancelled {
		t.Fatalf("after cancel: calls %v, status %+v", f.runs.calls, st)
	}

	if err := f.dagRuns.SetCancel(ctx, "scr", false); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	if !slices.Contains(f.runs.calls, "resume "+id) {
		t.Fatalf("after resume: calls %v", f.runs.calls)
	}

	f.runs.phases["r-orphan"] = api.RunRunning // its DagRun was deleted
	f.pass(t)
	if !slices.Contains(f.runs.calls, "cancel r-orphan") {
		t.Errorf("an active run without a DagRun must be cancelled: %v", f.runs.calls)
	}
}

func TestGateBlocksCancelledDeletedAndRecreatedRuns(t *testing.T) {
	f := newFixture(t, newDagRun("scr", "u1", goodSpec))
	ctx := context.Background()
	if block, owner, err := f.dagRuns.Gate(ctx, "scr", RunID("u1")); err != nil || block != "" || owner.UID != "u1" {
		t.Errorf("open gate: %q %v %v", block, owner, err)
	}
	if block, _, _ := f.dagRuns.Gate(ctx, "scr", RunID("u-old")); block != engine.BlockGone {
		t.Errorf("a DagRun created again under the same name is another run: %q", block)
	}
	f.dagRuns.SetCancel(ctx, "scr", true)
	if block, _, _ := f.dagRuns.Gate(ctx, "scr", RunID("u1")); block != engine.BlockCancelled {
		t.Errorf("cancelled: %q", block)
	}
	if block, _, _ := f.dagRuns.Gate(ctx, "gone", RunID("u9")); block != engine.BlockGone {
		t.Errorf("deleted: %q", block)
	}
}
