// Package cli is the dce command line. Runs are DagRun objects, so kubectl works too
// (kubectl create -f dagrun.yaml, kubectl get dagruns); this adds following a run and fetching
// its output files, which kubectl cannot. It links only the api package of the driver.
package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/sajonaro/distr-comp-eng/internal/api"
)

// DefaultURL is the driver of the local kind setup.
const DefaultURL = "http://localhost:18080"

const (
	pollInterval   = 2 * time.Second
	requestTimeout = time.Minute
	printMaxBytes  = 16 << 10 // small text outputs are printed after download
)

// command is one subcommand: its arguments, and what it does with them.
type command struct {
	args     string // usage, e.g. "RUN [TASK]"
	help     string
	min, max int  // positional arguments
	withOut  bool // takes -out
	run      func(c *cli, ctx context.Context, args []string) error
}

var commands = map[string]command{
	"run":    {args: "FILE", help: "submit, follow, download the final tasks' files", min: 1, max: 1, withOut: true, run: (*cli).runCmd},
	"submit": {args: "FILE", help: "submit only; prints the run name", min: 1, max: 1, run: (*cli).submitCmd},
	"ls":     {help: "runs, newest first", run: (*cli).lsCmd},
	"status": {args: "RUN", help: "every task, attempts, failures", min: 1, max: 1, run: (*cli).statusCmd},
	"watch":  {args: "RUN", help: "status, refreshed until the run ends", min: 1, max: 1, run: (*cli).watchCmd},
	"get":    {args: "RUN [TASK]", help: "download a task's files (default: the final tasks')", min: 1, max: 2, withOut: true, run: (*cli).getCmd},
	"files":  {args: "RUN TASK", help: "list a task's output files", min: 2, max: 2, run: (*cli).filesCmd},
	"cat":    {args: "RUN TASK FILE", help: "print one output file", min: 3, max: 3, run: (*cli).catCmd},
	"cancel": {args: "RUN", help: "cancel a run", min: 1, max: 1, run: (*cli).cancelCmd},
	"resume": {args: "RUN", help: "resume a cancelled run", min: 1, max: 1, run: (*cli).resumeCmd},
}

// cli runs commands against one driver.
type cli struct {
	url    string
	api    *http.Client // small JSON requests
	files  *http.Client // downloads: as long as they take
	stdout io.Writer
	out    string // where downloads go
}

// Main runs the command line against the driver at baseURL and returns the exit code.
func Main(ctx context.Context, baseURL string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	cmd, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "dce: unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
	c := &cli{url: strings.TrimRight(baseURL, "/"), api: &http.Client{Timeout: requestTimeout},
		files: &http.Client{}, stdout: stdout}
	flags := flag.NewFlagSet("dce "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	opts := ""
	if cmd.withOut {
		flags.StringVar(&c.out, "out", "results", "where files go: <out>/<run>/")
		opts = "[-out DIR] "
	}
	flags.Usage = func() {
		fmt.Fprintf(stderr, "usage: dce %s %s%s\n  %s\n", args[0], opts, cmd.args, cmd.help)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	if n := flags.NArg(); n < cmd.min || n > cmd.max {
		flags.Usage()
		return 2
	}
	if err := cmd.run(c, ctx, flags.Args()); err != nil {
		fmt.Fprintln(stderr, "dce:", err)
		return 1
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: dce COMMAND [ARGS]   (driver: $DCE_URL; flags go before arguments)")
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		c := commands[name]
		fmt.Fprintf(w, "  %-7s %-14s %s\n", name, c.args, c.help)
	}
}

// ------------------------------------------------------------------------- commands

func (c *cli) submitCmd(ctx context.Context, args []string) error {
	_, err := c.submit(ctx, args[0])
	return err
}

func (c *cli) runCmd(ctx context.Context, args []string) error {
	name, err := c.submit(ctx, args[0])
	if err != nil {
		return err
	}
	run, err := c.follow(ctx, name)
	if err != nil {
		return err
	}
	if run.Phase != api.RunSucceeded {
		explainFailure(c.stdout, run)
		return fmt.Errorf("run %s %s", name, run.Phase)
	}
	var saved []string
	for _, sink := range sinks(run) {
		files, err := c.download(ctx, name, sink)
		if err != nil {
			return err
		}
		saved = append(saved, files...)
	}
	fmt.Fprintf(c.stdout, "\nresults: %s\n", cmp.Or(strings.Join(saved, ", "), "(the final tasks wrote no files)"))
	return nil
}

func (c *cli) lsCmd(ctx context.Context, _ []string) error {
	var runs []api.RunSummary
	if err := c.get(ctx, &runs, "runs"); err != nil {
		return err
	}
	for _, r := range runs {
		fmt.Fprintf(c.stdout, "%-28s %-10s %-7s %s\n", r.Run, cmp.Or(string(r.Phase), "-"), r.Progress, r.Created)
	}
	return nil
}

func (c *cli) statusCmd(ctx context.Context, args []string) error {
	run, err := c.status(ctx, args[0])
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, render(run))
	return nil
}

func (c *cli) watchCmd(ctx context.Context, args []string) error {
	for {
		run, err := c.status(ctx, args[0])
		if err != nil {
			return err
		}
		fmt.Fprint(c.stdout, "\033[2J\033[H"+render(run)+"\n")
		if run.Phase.Ended() {
			return nil
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return err
		}
	}
}

func (c *cli) getCmd(ctx context.Context, args []string) error {
	tasks := args[1:]
	if len(tasks) == 0 {
		run, err := c.status(ctx, args[0])
		if err != nil {
			return err
		}
		tasks = sinks(run)
	}
	for _, task := range tasks {
		files, err := c.download(ctx, args[0], task)
		if err != nil {
			return err
		}
		for _, f := range files {
			fmt.Fprintln(c.stdout, f)
		}
	}
	return nil
}

func (c *cli) filesCmd(ctx context.Context, args []string) error {
	files, err := c.list(ctx, args[0], args[1])
	for _, f := range files {
		fmt.Fprintf(c.stdout, "%14d  %s\n", f.Bytes, f.Name)
	}
	return err
}

func (c *cli) catCmd(ctx context.Context, args []string) error {
	return c.fetch(ctx, c.stdout, args[0], args[1], args[2])
}

func (c *cli) cancelCmd(ctx context.Context, args []string) error {
	return c.post(ctx, args[0], "cancel", "cancel requested")
}

func (c *cli) resumeCmd(ctx context.Context, args []string) error {
	return c.post(ctx, args[0], "resume", "resume requested")
}

// ------------------------------------------------------------------------ run flow

func (c *cli) submit(ctx context.Context, file string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	manifest, err := yaml.YAMLToJSON(b)
	if err != nil {
		return "", fmt.Errorf("%s: %w", file, err)
	}
	var sub api.Submitted
	if err := c.call(ctx, http.MethodPost, manifest, &sub, "runs"); err != nil {
		return "", err
	}
	fmt.Fprintf(c.stdout, "submitted %s: %d tasks\n", sub.Run, len(sub.Tasks))
	return sub.Run, nil
}

// follow prints one line whenever something changes, until the run ends.
func (c *cli) follow(ctx context.Context, name string) (api.Run, error) {
	start, last := time.Now(), ""
	for {
		run, err := c.status(ctx, name)
		if err != nil {
			return run, err
		}
		if line := progressLine(run); line != last {
			fmt.Fprintf(c.stdout, "[%5.0fs] %s\n", time.Since(start).Seconds(), line)
			last = line
		}
		if run.Phase.Ended() {
			return run, nil
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return run, err
		}
	}
}

// download saves every output file of a task under <out>/<run>/ and prints the small text
// ones. A file name that would land outside that directory is refused.
func (c *cli) download(ctx context.Context, run, task string) ([]string, error) {
	files, err := c.list(ctx, run, task)
	if err != nil {
		return nil, err
	}
	var saved []string
	for _, f := range files {
		if !filepath.IsLocal(filepath.FromSlash(f.Name)) {
			return saved, fmt.Errorf("refusing to save %q outside %s", f.Name, c.out)
		}
		p := filepath.Join(c.out, run, filepath.FromSlash(f.Name))
		if err := c.save(ctx, p, run, task, f.Name); err != nil {
			return saved, err
		}
		saved = append(saved, p)
		if ext := filepath.Ext(p); (ext == ".txt" || ext == ".md") && f.Bytes <= printMaxBytes {
			if text, err := os.ReadFile(p); err == nil {
				fmt.Fprintf(c.stdout, "\n%s\n", bytes.TrimRight(text, "\n"))
			}
		}
	}
	return saved, nil
}

func (c *cli) save(ctx context.Context, p, run, task, name string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.Create(p)
	if err != nil {
		return err
	}
	if err := c.fetch(ctx, f, run, task, name); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ------------------------------------------------------------------------- render

func progressLine(run api.Run) string {
	var done int
	var active, retried []string
	for _, t := range run.Tasks {
		switch {
		case t.Phase == api.TaskSucceeded:
			done++
		case t.Phase.Active():
			active = append(active, t.Name)
		}
		if len(t.Attempts) > 1 {
			retried = append(retried, t.Name)
		}
	}
	total := "?"
	if len(run.Tasks) > 0 {
		total = fmt.Sprint(len(run.Tasks))
	}
	line := fmt.Sprintf("%-9s %d/%s done", run.Phase, done, total)
	if len(active) > 0 {
		line += "   running: " + short(active)
	}
	if len(retried) > 0 {
		line += "   retried: " + short(retried)
	}
	return line
}

func short(names []string) string {
	const n = 6
	if len(names) <= n {
		return strings.Join(names, " ")
	}
	return fmt.Sprintf("%s +%d", strings.Join(names[:n], " "), len(names)-n)
}

var icons = map[api.TaskPhase]string{
	api.TaskPending: "·", api.TaskRunning: "▶", api.TaskBackoff: "↻", api.TaskSucceeded: "✔",
	api.TaskFailed: "✘", api.TaskSkipped: "-", api.TaskCancelled: "⊘", api.TaskPaused: "‖",
}

func render(run api.Run) string {
	var b strings.Builder
	fmt.Fprintf(&b, "run %s  (%s)  [%s]", run.Run, run.RunID, run.Phase)
	for _, t := range run.Tasks {
		fmt.Fprintf(&b, "\n  %s %-12s %-4s %-10s", cmp.Or(icons[t.Phase], "?"), t.Name, t.Device, t.Phase)
		if len(t.Attempts) == 0 {
			continue
		}
		last := t.Attempts[len(t.Attempts)-1]
		fmt.Fprintf(&b, " attempt %d  job %s", last.Number, last.Job)
		for _, a := range slices.Backward(t.Attempts) {
			if a.Phase == api.TaskFailed {
				fmt.Fprintf(&b, "   (last failure: %s, exit %s)", why(a), exitCode(a))
				break
			}
		}
	}
	if run.Error != "" {
		fmt.Fprintf(&b, "\n  error: %s", run.Error)
	}
	return b.String()
}

func explainFailure(w io.Writer, run api.Run) {
	fmt.Fprintf(w, "\nrun %s %s: %s\n", run.Run, run.Phase, run.Error)
	for _, t := range run.Tasks {
		if t.Phase != api.TaskFailed || len(t.Attempts) == 0 {
			continue
		}
		a := t.Attempts[len(t.Attempts)-1]
		fmt.Fprintf(w, "  ✘ %s: %s, exit %s, %d attempt(s)\n", t.Name, why(a), exitCode(a), len(t.Attempts))
		for _, line := range a.LogTail {
			fmt.Fprintf(w, "      | %s\n", line)
		}
	}
	fmt.Fprintf(w, "details: dce status %s\n", run.Run)
}

func why(a api.Attempt) string { return cmp.Or(a.ContainerReason, a.Reason) }

func exitCode(a api.Attempt) string {
	if a.ExitCode == nil {
		return "-"
	}
	return fmt.Sprint(*a.ExitCode)
}

func sinks(run api.Run) []string {
	if run.Result == nil {
		return nil
	}
	return run.Result.Sinks
}

// --------------------------------------------------------------------------- HTTP

func (c *cli) status(ctx context.Context, run string) (api.Run, error) {
	var r api.Run
	return r, c.get(ctx, &r, "runs", run)
}

func (c *cli) list(ctx context.Context, run, task string) ([]api.File, error) {
	var files []api.File
	return files, c.get(ctx, &files, "runs", run, "tasks", task, "files")
}

// fetch streams one output file to w.
func (c *cli) fetch(ctx context.Context, w io.Writer, run, task, name string) error {
	segments := append([]string{"runs", run, "tasks", task, "files"}, strings.Split(name, "/")...)
	resp, err := c.do(ctx, c.files, http.MethodGet, nil, segments...)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	return err
}

func (c *cli) get(ctx context.Context, out any, segments ...string) error {
	return c.call(ctx, http.MethodGet, nil, out, segments...)
}

func (c *cli) post(ctx context.Context, run, action, done string) error {
	if err := c.call(ctx, http.MethodPost, nil, nil, "runs", run, action); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "%s: %s\n", run, done)
	return nil
}

// call sends a JSON request and decodes the answer into out, if any.
func (c *cli) call(ctx context.Context, method string, body []byte, out any, segments ...string) error {
	resp, err := c.do(ctx, c.api, method, body, segments...)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// do sends a request to the URL path made of segments, each escaped, and turns an error
// answer into an error.
func (c *cli) do(ctx context.Context, client *http.Client, method string, body []byte, segments ...string) (*http.Response, error) {
	escaped := make([]string, len(segments))
	for i, s := range segments {
		escaped[i] = url.PathEscape(s)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+"/"+strings.Join(escaped, "/"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the DCE driver at %s (set DCE_URL): %w", c.url, err)
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e api.Error
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return nil, errors.New(e.Error)
	}
	return nil, fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
