// Package config holds the driver's settings, read once from DCE_* environment variables.
//
//	DCE_NAMESPACE        namespace of DagRuns and Jobs                     (dce)
//	DCE_DB_URL           DBOS system database (Postgres)                   (postgres://dce:dce@localhost:5432/dce)
//	DCE_DATA             default data volume, JSON {"claim": ...}          (none: DagRuns must set cluster.data)
//	DCE_DRIVER_DATA      where the driver sees that volume, to serve files (/dce/data)
//	DCE_DEFAULT_IMAGE    image for nodes that set none                     (none: nodes or cluster.image must)
//	DCE_IMAGE_REWRITE    JSON {prefix: replacement}, e.g. local image names -> a registry
//	DCE_PULL_POLICY      imagePullPolicy of task pods                      (IfNotPresent)
//	DCE_GPU              JSON: resource, node_selector, tolerations, runtime_class
//	DCE_MAX_PODS         dce-cpu queue size, across all runs               (8)
//	DCE_MAX_GPU_PODS     dce-gpu queue size, across all runs               (1)
//	DCE_POLL_S           how often a running Job is checked                (2)
//	DCE_RESYNC_S         how often every unfinished DagRun is reconciled   (5)
//	DCE_JOB_TTL_S        how long finished Jobs (and their logs) are kept  (3600)
//	DCE_LISTEN           address of the HTTP API                           (:8000)
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/sajonaro/distr-comp-eng/internal/spec"
)

// GPU is how GPU tasks reach GPU nodes on this cluster.
type GPU struct {
	Resource     string              `json:"resource"`
	NodeSelector map[string]string   `json:"node_selector,omitempty"`
	Tolerations  []corev1.Toleration `json:"tolerations,omitempty"`
	RuntimeClass string              `json:"runtime_class,omitempty"`
}

// Settings of the driver.
type Settings struct {
	Namespace    string
	DBURL        string
	Data         *spec.Volume
	DriverData   string
	DefaultImage string
	ImageRewrite map[string]string
	PullPolicy   corev1.PullPolicy
	GPU          GPU
	MaxPods      int
	MaxGPUPods   int
	Poll         time.Duration
	Resync       time.Duration
	JobTTL       time.Duration
	Listen       string
}

// Defaults are the settings when no DCE_* variable is set.
func Defaults() Settings {
	return Settings{
		Namespace:  "dce",
		DBURL:      "postgres://dce:dce@localhost:5432/dce",
		DriverData: "/dce/data",
		PullPolicy: corev1.PullIfNotPresent,
		GPU:        GPU{Resource: "nvidia.com/gpu"},
		MaxPods:    8,
		MaxGPUPods: 1,
		Poll:       2 * time.Second,
		Resync:     5 * time.Second,
		JobTTL:     time.Hour,
		Listen:     ":8000",
	}
}

// FromEnv reads DCE_* variables over the defaults. lookup is os.LookupEnv, or a map in tests.
func FromEnv(lookup func(string) (string, bool)) (Settings, error) {
	s := Defaults()
	r := reader{lookup: lookup}
	r.str("DCE_NAMESPACE", &s.Namespace)
	r.str("DCE_DB_URL", &s.DBURL)
	r.json("DCE_DATA", &s.Data)
	r.str("DCE_DRIVER_DATA", &s.DriverData)
	r.str("DCE_DEFAULT_IMAGE", &s.DefaultImage)
	r.json("DCE_IMAGE_REWRITE", &s.ImageRewrite)
	r.str("DCE_PULL_POLICY", (*string)(&s.PullPolicy))
	r.json("DCE_GPU", &s.GPU) // merged over the default: {"runtime_class": ...} keeps the resource
	r.int("DCE_MAX_PODS", &s.MaxPods)
	r.int("DCE_MAX_GPU_PODS", &s.MaxGPUPods)
	r.seconds("DCE_POLL_S", &s.Poll)
	r.seconds("DCE_RESYNC_S", &s.Resync)
	r.seconds("DCE_JOB_TTL_S", &s.JobTTL)
	r.str("DCE_LISTEN", &s.Listen)
	r.check("DCE_MAX_PODS", s.MaxPods > 0, "must be at least 1")
	r.check("DCE_MAX_GPU_PODS", s.MaxGPUPods >= 0, "must be 0 (no GPU tasks) or more")
	r.check("DCE_POLL_S", s.Poll > 0, "must be more than 0")
	r.check("DCE_RESYNC_S", s.Resync > 0, "must be more than 0")
	r.check("DCE_JOB_TTL_S", s.JobTTL >= 0, "must be 0 or more")
	return s, errors.Join(r.errs...)
}

// FromOS reads the process environment.
func FromOS() (Settings, error) { return FromEnv(os.LookupEnv) }

// Image is the image a pod actually runs: the task's or the default, after the longest
// matching rewrite. "" means there is none.
func (s Settings) Image(image string) string {
	if image == "" {
		image = s.DefaultImage
	}
	best := ""
	for prefix := range s.ImageRewrite {
		if strings.HasPrefix(image, prefix) && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best == "" || image == "" {
		return image
	}
	return s.ImageRewrite[best] + strings.TrimPrefix(image, best)
}

// reader collects every bad variable instead of stopping at the first.
type reader struct {
	lookup func(string) (string, bool)
	errs   []error
}

func (r *reader) get(name string) (string, bool) {
	v, ok := r.lookup(name)
	return v, ok && v != ""
}

func (r *reader) fail(name string, err error) {
	r.errs = append(r.errs, fmt.Errorf("%s: %w", name, err))
}

func (r *reader) check(name string, ok bool, problem string) {
	if !ok {
		r.fail(name, errors.New(problem))
	}
}

func (r *reader) str(name string, dst *string) {
	if v, ok := r.get(name); ok {
		*dst = v
	}
}

func (r *reader) int(name string, dst *int) {
	if v, ok := r.get(name); ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			r.fail(name, err)
		}
		*dst = n
	}
}

func (r *reader) seconds(name string, dst *time.Duration) {
	if v, ok := r.get(name); ok {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			r.fail(name, err)
		}
		*dst = time.Duration(f * float64(time.Second))
	}
}

func (r *reader) json(name string, dst any) {
	if v, ok := r.get(name); ok {
		if err := json.Unmarshal([]byte(v), dst); err != nil {
			r.fail(name, err)
		}
	}
}
