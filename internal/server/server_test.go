package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/config"
	"github.com/sajonaro/distr-comp-eng/internal/kube"
)

type fakeDagRuns struct{ runs map[string]*kube.DagRun }

func (f *fakeDagRuns) List(context.Context) ([]kube.DagRun, error) {
	var out []kube.DagRun
	for _, dr := range f.runs {
		out = append(out, *dr)
	}
	return out, nil
}

func (f *fakeDagRuns) Get(_ context.Context, name string) (*kube.DagRun, error) {
	return f.runs[name], nil
}

func (f *fakeDagRuns) Create(_ context.Context, name string, _ json.RawMessage) error {
	f.runs[name] = &kube.DagRun{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-" + k8stypes.UID(name)}}
	return nil
}

func (f *fakeDagRuns) SetCancel(_ context.Context, name string, cancel bool) error {
	f.runs[name].Spec.Cancel = cancel
	return nil
}

// fakeRuns: every task of every run has succeeded into <task>/attempt-1.
type fakeRuns struct{}

func (fakeRuns) View(runID string) (api.RunView, error) {
	return api.RunView{RunID: runID, Phase: api.RunSucceeded}, nil
}

func (fakeRuns) OutputDir(_, task string) (string, error) {
	if task == "pending" {
		return "", nil
	}
	return task + "/attempt-1", nil
}

func newServer(t *testing.T) (*httptest.Server, *fakeDagRuns) {
	t.Helper()
	data := t.TempDir()
	out := filepath.Join(data, "report", "attempt-1")
	if err := os.MkdirAll(filepath.Join(out, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"index.html": "<p>hi</p>", "sub/summary.txt": "SCR 10.80"} {
		if err := os.WriteFile(filepath.Join(out, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(data, "secret"), []byte("no"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := config.Defaults()
	s.DriverData, s.Data = data, nil
	dagRuns := &fakeDagRuns{runs: map[string]*kube.DagRun{"scr": {ObjectMeta: metav1.ObjectMeta{Name: "scr", UID: "u1"}}}}
	srv := httptest.NewServer(New(fakeRuns{}, dagRuns, s))
	t.Cleanup(srv.Close)
	return srv, dagRuns
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestSubmitValidatesBeforeCreating(t *testing.T) {
	srv, dagRuns := newServer(t)
	post := func(body string) (int, string) {
		resp, err := http.Post(srv.URL+"/runs", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	ok := `{"kind": "DagRun", "metadata": {"generateName": "scr-"}, "spec": {"cluster": {"data": {"host_path": "/d"}},
		"nodes": [{"name": "a", "command": "true", "image": "img", "fan_out": 2}]}}`
	code, body := post(ok)
	var sub api.Submitted
	if err := json.Unmarshal([]byte(body), &sub); code != http.StatusCreated || err != nil || len(sub.Tasks) != 2 {
		t.Fatalf("%d %s", code, body)
	}
	if !strings.HasPrefix(sub.Run, "scr-") || dagRuns.runs[sub.Run] == nil {
		t.Errorf("run %q was not created", sub.Run)
	}
	for body, want := range map[string]string{
		`{"kind": "Pod"}`: "expected a DagRun",
		`{"kind": "DagRun", "spec": {"nodes": [{"name": "a", "command": "true", "image": "i"}]}}`: "DCE_DATA",
		`{"kind": "DagRun", "spec": {"nodes": [{"name": "A"}]}}`:                                  "nodes[0].name",
		`not json`: "not a JSON manifest",
	} {
		if code, got := post(body); code < 400 || !strings.Contains(got, want) {
			t.Errorf("%s -> %d %s, want an error with %q", body, code, got, want)
		}
	}
}

func TestFilesAreServedFromTheTaskOutputOnly(t *testing.T) {
	srv, _ := newServer(t)
	if code, body := get(t, srv.URL+"/runs/scr/tasks/report/files"); code != 200 ||
		!strings.Contains(body, `"index.html"`) || !strings.Contains(body, `"sub/summary.txt"`) {
		t.Errorf("files: %d %s", code, body)
	}
	if code, body := get(t, srv.URL+"/runs/scr/tasks/report/files/index.html"); code != 200 || body != "<p>hi</p>" {
		t.Errorf("index.html: %d %q", code, body)
	}
	if code, body := get(t, srv.URL+"/runs/scr/tasks/report/files/sub/summary.txt"); code != 200 || body != "SCR 10.80" {
		t.Errorf("summary: %d %q", code, body)
	}
	for _, path := range []string{"/runs/scr/tasks/report/files/..%2f..%2fsecret", "/runs/scr/tasks/report/files/nope",
		"/runs/scr/tasks/pending/files", "/runs/other"} {
		if code, _ := get(t, srv.URL+path); code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", path, code)
		}
	}
}

func TestCancelAndResumeSetTheSpec(t *testing.T) {
	srv, dagRuns := newServer(t)
	for _, step := range []struct {
		path string
		want bool
	}{{"/runs/scr/cancel", true}, {"/runs/scr/resume", false}} {
		resp, err := http.Post(srv.URL+step.path, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || dagRuns.runs["scr"].Spec.Cancel != step.want {
			t.Errorf("%s: %d, cancel %v", step.path, resp.StatusCode, dagRuns.runs["scr"].Spec.Cancel)
		}
	}
}
