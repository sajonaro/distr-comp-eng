// Package server is the driver's HTTP API, a convenience for the dce CLI. The Kubernetes API
// is the real interface (a run is a DagRun object): this creates and patches DagRuns, and
// serves task output files from the data volume, which kubectl cannot. No state lives here.
//
//	GET  /healthz
//	POST /runs                                  a DagRun manifest -> api.Submitted
//	GET  /runs                                  []api.RunSummary, newest first
//	GET  /runs/{run}                            api.Run: phase, tasks, attempts, result
//	GET  /runs/{run}/tasks/{task}/files         []api.File
//	GET  /runs/{run}/tasks/{task}/files/{path}  one of them
//	POST /runs/{run}/cancel | /resume
//
// Errors are JSON api.Error bodies.
package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/sajonaro/distr-comp-eng/internal/api"
	"github.com/sajonaro/distr-comp-eng/internal/config"
	"github.com/sajonaro/distr-comp-eng/internal/kube"
	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

const maxManifest = 1 << 20 // bytes

// Runs is what the API reads from the engine.
type Runs interface {
	View(runID string) (api.RunView, error)
	OutputDir(runID, task string) (string, error)
}

// DagRuns is what the API reads and writes of DagRun objects.
type DagRuns interface {
	List(ctx context.Context) ([]kube.DagRun, error)
	Get(ctx context.Context, name string) (*kube.DagRun, error)
	Create(ctx context.Context, name string, rawSpec json.RawMessage) error
	SetCancel(ctx context.Context, name string, cancel bool) error
}

type server struct {
	runs     Runs
	dagRuns  DagRuns
	settings config.Settings
}

// New returns the API's handler.
func New(runs Runs, dagRuns DagRuns, s config.Settings) http.Handler {
	srv := &server{runs: runs, dagRuns: dagRuns, settings: s}
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", handler(func(w http.ResponseWriter, _ *http.Request) error {
		return reply(w, http.StatusOK, map[string]string{"ok": "yes"})
	}))
	mux.Handle("POST /runs", handler(srv.submit))
	mux.Handle("GET /runs", handler(srv.list))
	mux.Handle("GET /runs/{run}", handler(srv.status))
	mux.Handle("GET /runs/{run}/tasks/{task}/files", handler(srv.files))
	mux.Handle("GET /runs/{run}/tasks/{task}/files/{path...}", handler(srv.file))
	mux.Handle("POST /runs/{run}/cancel", handler(srv.setCancel(true)))
	mux.Handle("POST /runs/{run}/resume", handler(srv.setCancel(false)))
	return mux
}

// httpError is an error with the status code to answer it with.
type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

func fail(code int, format string, args ...any) error {
	return &httpError{code: code, msg: fmt.Sprintf(format, args...)}
}

// handler answers an error as JSON, with its status code: an httpError's, the Kubernetes
// API's, or 500.
type handler func(w http.ResponseWriter, r *http.Request) error

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	err := h(w, r)
	if err == nil {
		return
	}
	code := http.StatusInternalServerError
	var he *httpError
	var status apierrors.APIStatus
	switch {
	case errors.As(err, &he):
		code = he.code
	case errors.As(err, &status):
		code = int(status.Status().Code)
	}
	if err := reply(w, code, api.Error{Error: err.Error()}); err != nil {
		slog.Warn("write error answer", "err", err)
	}
}

// reply encodes v before writing anything, so an encoding error can still become a 500.
func reply(w http.ResponseWriter, code int, v any) error {
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(v); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, err := w.Write(b.Bytes())
	return err
}

type manifest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name         string `json:"name"`
		GenerateName string `json:"generateName"`
	} `json:"metadata"`
	Spec json.RawMessage `json:"spec"`
}

// submit creates a DagRun from a manifest. A random suffix makes every submit a new run. The
// spec is validated here, so the CLI gets the error instead of a Failed DagRun.
func (s *server) submit(w http.ResponseWriter, r *http.Request) error {
	var m manifest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxManifest)).Decode(&m); err != nil {
		return fail(http.StatusBadRequest, "not a JSON manifest: %v", err)
	}
	if m.Kind != "DagRun" {
		return fail(http.StatusUnprocessableEntity, "expected a DagRun manifest (dce.dev/v1alpha1, kind DagRun)")
	}
	name := runName(cmp.Or(m.Metadata.Name, strings.TrimRight(m.Metadata.GenerateName, "-"), "run"))
	d, err := spec.Decode(name, m.Spec)
	if err == nil {
		dr := &kube.DagRun{Spec: kube.DagRunSpec{Cluster: d.Cluster, Nodes: d.Nodes}}
		dr.Name = name
		d, err = kube.DagFrom(dr, s.settings)
	}
	if err != nil {
		return fail(http.StatusUnprocessableEntity, "%s", kube.OneLine(err))
	}
	if err := s.dagRuns.Create(r.Context(), name, m.Spec); err != nil {
		return err
	}
	tasks, err := spec.Expand(d)
	if err != nil {
		return err
	}
	out := api.Submitted{Run: name, Tasks: make([]string, len(tasks))}
	for i, t := range tasks {
		out.Tasks[i] = t.Name
	}
	return reply(w, http.StatusCreated, out)
}

// runName is base plus a random suffix: a valid, fresh DagRun name.
func runName(base string) string {
	return fmt.Sprintf("%.40s-%s", base, strings.ToLower(rand.Text()[:6]))
}

func (s *server) list(w http.ResponseWriter, r *http.Request) error {
	objects, err := s.dagRuns.List(r.Context())
	if err != nil {
		return err
	}
	slices.SortFunc(objects, func(a, b kube.DagRun) int { return b.CreationTimestamp.Compare(a.CreationTimestamp.Time) })
	runs := make([]api.RunSummary, len(objects))
	for i, d := range objects {
		runs[i] = api.RunSummary{
			Run: d.Name, Created: d.CreationTimestamp.UTC().Format(time.RFC3339),
			Phase: d.Status.Phase, Progress: d.Status.Progress, RunID: d.Status.RunID,
		}
	}
	return reply(w, http.StatusOK, runs)
}

func (s *server) status(w http.ResponseWriter, r *http.Request) error {
	dr, err := s.dagRun(r)
	if err != nil {
		return err
	}
	v, err := s.runs.View(kube.RunID(dr.UID))
	if err != nil {
		return err
	}
	v.Phase = cmp.Or(v.Phase, dr.Status.Phase, api.RunPending) // a rejected run never starts
	v.Error = cmp.Or(v.Error, dr.Status.Message)
	return reply(w, http.StatusOK, api.Run{RunView: v, Run: dr.Name})
}

func (s *server) files(w http.ResponseWriter, r *http.Request) error {
	root, err := s.taskDir(r)
	if err != nil {
		return err
	}
	defer root.Close()
	files := []api.File{}
	err = fs.WalkDir(root.FS(), ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		files = append(files, api.File{Name: p, Bytes: info.Size()})
		return nil
	})
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, files)
}

func (s *server) file(w http.ResponseWriter, r *http.Request) error {
	root, err := s.taskDir(r)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.Open(path.Clean(r.PathValue("path")))
	if err != nil {
		return fail(http.StatusNotFound, "no such file")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return fail(http.StatusNotFound, "no such file")
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
	return nil
}

// taskDir opens a task's output directory. Paths under an os.Root cannot escape it.
func (s *server) taskDir(r *http.Request) (*os.Root, error) {
	dr, err := s.dagRun(r)
	if err != nil {
		return nil, err
	}
	task := r.PathValue("task")
	rel, err := s.runs.OutputDir(kube.RunID(dr.UID), task)
	if err != nil {
		return nil, err
	}
	if rel == "" {
		return nil, fail(http.StatusNotFound, "%s has no output (not succeeded yet?)", task)
	}
	root, err := os.OpenRoot(path.Join(s.settings.DriverData, rel))
	if err != nil {
		return nil, fail(http.StatusNotFound, "%s is not visible to the driver (data on another volume?)", rel)
	}
	return root, nil
}

func (s *server) setCancel(cancel bool) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		dr, err := s.dagRun(r)
		if err != nil {
			return err
		}
		if err := s.dagRuns.SetCancel(r.Context(), dr.Name, cancel); err != nil {
			return err
		}
		return reply(w, http.StatusOK, map[string]any{"run": dr.Name, "cancel": cancel})
	}
}

func (s *server) dagRun(r *http.Request) (*kube.DagRun, error) {
	name := r.PathValue("run")
	dr, err := s.dagRuns.Get(r.Context(), name)
	if err != nil {
		return nil, err
	}
	if dr == nil {
		return nil, fail(http.StatusNotFound, "no DagRun %q", name)
	}
	return dr, nil
}
