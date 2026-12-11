package buildverify

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeDocker writes a docker stand-in whose `run` fails like a broken image pull (exit 125, the
// docker CLI's own error code) for the first failRuns calls, then answers `go version`.
func fakeDocker(t *testing.T, failRuns int) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
count="` + dir + `/runs"
case "$1" in
version) echo 29.0.0 ;;
run)
  n=$(cat "$count" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$count"
  if [ "$n" -le ` + strconv.Itoa(failRuns) + ` ]; then
    echo "docker: Error response from daemon: Get \"https://registry-1.docker.io/v2/\": net/http: TLS handshake timeout." >&2
    exit 125
  fi
  echo "go version go1.25.11 linux/amd64" ;;
esac
exit 0
`
	p := filepath.Join(dir, "docker")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// B43.64 — lens main 5af055c went red on "could not determine the sandbox toolchain version": the
// attest e2e test is the first in CI to run the sandbox image, so its `go version` run is the one that
// pulls golang:1.25-alpine, and one failed pull refused the whole verdict. The lookup retries a
// failure of docker itself.
func TestToolchainVersion_SurvivesAFailedImagePull(t *testing.T) {
	v := NewVerifier(true, WithDocker(fakeDocker(t, 1)))
	got, detail := v.toolchainVersion(context.Background(), t.TempDir())
	if got != "go1.25.11" {
		t.Fatalf("one failed image pull must not lose the toolchain version; got %q (%s)", got, detail)
	}
}

// When docker keeps failing, the refusal names docker's own words, so the next red says why.
func TestToolchainVersion_RefusalNamesTheDockerError(t *testing.T) {
	v := NewVerifier(true, WithDocker(fakeDocker(t, 9)))
	got, detail := v.toolchainVersion(context.Background(), t.TempDir())
	if got != "" || !strings.Contains(detail, "TLS handshake timeout") {
		t.Fatalf("want no version and docker's error in the detail; got %q, %q", got, detail)
	}
}
