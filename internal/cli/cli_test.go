package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sajonaro/distr-comp-eng/internal/api"
)

func sampleRun() api.Run {
	exit := int32(137)
	return api.Run{Run: "scr-1", RunView: api.RunView{
		RunID: "r1", Phase: api.RunRunning,
		Tasks: []api.TaskView{
			{Name: "prepare", Device: "cpu", TaskState: api.TaskState{Phase: api.TaskSucceeded,
				Attempts: []api.Attempt{{Number: 1, Job: "r1-prepare-a1", Outcome: api.Outcome{Phase: api.TaskSucceeded}}}}},
			{Name: "simulate-0", Device: "cpu", TaskState: api.TaskState{Phase: api.TaskRunning, Attempts: []api.Attempt{
				{Number: 1, Job: "r1-simulate-0-a1", Outcome: api.Outcome{Phase: api.TaskFailed, ContainerReason: "OOMKilled", ExitCode: &exit}},
				{Number: 2, Job: "r1-simulate-0-a2", Outcome: api.Outcome{Phase: api.TaskRunning}}}}},
			{Name: "report", Device: "cpu", TaskState: api.TaskState{Phase: api.TaskPending}},
		},
	}}
}

func TestProgressLineAndRender(t *testing.T) {
	run := sampleRun()
	if got := progressLine(run); got != "Running   1/3 done   running: simulate-0   retried: simulate-0" {
		t.Errorf("progressLine = %q", got)
	}
	out := render(run)
	for _, want := range []string{"run scr-1  (r1)  [Running]", "attempt 2  job r1-simulate-0-a2", "last failure: OOMKilled, exit 137"} {
		if !strings.Contains(out, want) {
			t.Errorf("render lacks %q:\n%s", want, out)
		}
	}
}

// A driver that lists a file name escaping the output directory must not get it written.
func TestDownloadStaysInsideOut(t *testing.T) {
	files := []api.File{{Name: "results.xlsx", Bytes: 4}, {Name: "../../escape", Bytes: 1}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/files") {
			json.NewEncoder(w).Encode(files)
			return
		}
		w.Write([]byte("data"))
	}))
	defer srv.Close()
	out := t.TempDir()
	c := &cli{url: srv.URL, api: srv.Client(), files: srv.Client(), stdout: &bytes.Buffer{}, out: out}
	saved, err := c.download(context.Background(), "scr-1", "report")
	if err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("want a refusal, got %v", err)
	}
	if len(saved) != 1 || saved[0] != filepath.Join(out, "scr-1", "results.xlsx") {
		t.Errorf("saved %v", saved)
	}
	if b, _ := os.ReadFile(saved[0]); string(b) != "data" {
		t.Errorf("content %q", b)
	}
}

func TestFileNamesAreEscapedInURLs(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.URL.EscapedPath() }))
	defer srv.Close()
	c := &cli{url: srv.URL, api: srv.Client(), files: srv.Client(), stdout: &bytes.Buffer{}}
	if err := c.fetch(context.Background(), &bytes.Buffer{}, "scr-1", "report", "sub/a b#1?.txt"); err != nil {
		t.Fatal(err)
	}
	if want := "/runs/scr-1/tasks/report/files/sub/a%20b%231%3F.txt"; got != want {
		t.Errorf("path %q, want %q", got, want)
	}
}

func TestUsageErrors(t *testing.T) {
	var stderr bytes.Buffer
	if code := Main(context.Background(), "http://x", []string{"status"}, &bytes.Buffer{}, &stderr); code != 2 ||
		!strings.Contains(stderr.String(), "usage: dce status RUN") {
		t.Errorf("code %d, stderr %s", code, stderr.String())
	}
	if code := Main(context.Background(), "http://x", []string{"nope"}, &bytes.Buffer{}, &stderr); code != 2 {
		t.Errorf("unknown command: code %d", code)
	}
}
