package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestFromEnvReadsVariablesAndKeepsDefaults(t *testing.T) {
	s, err := FromEnv(env(map[string]string{
		"DCE_MAX_PODS":      "3",
		"DCE_DATA":          `{"claim": "nfs"}`,
		"DCE_GPU":           `{"runtime_class": "nvidia"}`,
		"DCE_IMAGE_REWRITE": `{"dce-": "reg:5000/dce-"}`,
		"DCE_POLL_S":        "0.5",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if s.MaxPods != 3 || s.Data.Claim != "nfs" || s.Poll != 500*time.Millisecond || s.Resync != 5*time.Second {
		t.Errorf("settings: %+v", s)
	}
	if s.GPU.Resource != "nvidia.com/gpu" || s.GPU.RuntimeClass != "nvidia" {
		t.Errorf("DCE_GPU must merge over the default: %+v", s.GPU)
	}
}

func TestFromEnvReportsEveryBadVariable(t *testing.T) {
	_, err := FromEnv(env(map[string]string{
		"DCE_MAX_PODS": "many", "DCE_DATA": "{", "DCE_POLL_S": "soon", "DCE_RESYNC_S": "0", "DCE_MAX_GPU_PODS": "-1",
	}))
	for _, name := range []string{"DCE_MAX_PODS", "DCE_DATA", "DCE_POLL_S", "DCE_RESYNC_S", "DCE_MAX_GPU_PODS"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("error %v does not name %s", err, name)
		}
	}
}

func TestImageRewriteUsesTheLongestPrefix(t *testing.T) {
	s := Defaults()
	s.ImageRewrite = map[string]string{"dce-": "reg/dce-", "dce-actuarial": "other/act"}
	for image, want := range map[string]string{
		"dce-actuarial:dev": "other/act:dev",
		"dce-go:dev":        "reg/dce-go:dev",
		"busybox":           "busybox",
		"":                  "",
	} {
		if got := s.Image(image); got != want {
			t.Errorf("Image(%q) = %q, want %q", image, got, want)
		}
	}
	s.DefaultImage = "dce-base:1"
	if got := s.Image(""); got != "reg/dce-base:1" {
		t.Errorf("default image: %q", got)
	}
}
