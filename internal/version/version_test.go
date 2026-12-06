package version

import (
	"strings"
	"testing"
)

func TestCurrentFormatsVersionBanner(t *testing.T) {
	info := Current()
	if info.Version == "" {
		t.Fatal("Version is empty")
	}
	if !strings.HasPrefix(info.Version, "v") && info.Version != "dev" {
		t.Errorf("Version = %q, want v-prefixed semantic version", info.Version)
	}
	s := info.String()
	for _, want := range []string{"he-ipv6-proxy ", "commit=", "built=", "go=", "platform="} {
		if !strings.Contains(s, want) {
			t.Errorf("String() = %q, missing %q", s, want)
		}
	}
}
