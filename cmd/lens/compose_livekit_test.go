package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// B68.48: the LiveKit media server runs beside lens only with `docker compose --profile calls`, and nothing in the
// compose file can store a call: no egress (recording) or ingress service, no volume on the media server beyond its
// two read-only config files, and its signalling is reached only through Caddy.
func TestComposeRunsLiveKitOffByDefaultAndStoresNoCall(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRootT(t), "docker-compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	compose := string(raw)
	if m := regexp.MustCompile(`(?im)^\s*image:\s*\S*(egress|ingress)\S*`).FindString(compose); m != "" {
		t.Fatalf("a service that can record or feed a call is configured: %q", strings.TrimSpace(m))
	}
	if m := regexp.MustCompile(`(?m)^  [a-z0-9_-]*(egress|ingress|record)[a-z0-9_-]*:\s*$`).FindString(compose); m != "" {
		t.Fatalf("a service that can record or feed a call is configured: %q", strings.TrimSpace(m))
	}

	block := composeServiceBlock(compose, "livekit")
	if block == "" {
		t.Fatal("docker-compose.yaml has no livekit service")
	}
	for _, want := range []string{
		`profiles: ["calls"]`,
		"image: livekit/livekit-server:",
		"- ./deploy/livekit/livekit.yaml:/etc/livekit.yaml:ro",
		"- ./deploy/livekit/start.sh:/etc/livekit/start.sh:ro",
		"read_only: true",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("the livekit service lacks %q", want)
		}
	}
	if n := len(regexp.MustCompile(`(?m)^\s+- [^"\s]+:/\S*`).FindAllString(block, -1)); n != 2 {
		t.Fatalf("the livekit service mounts %d paths, want only its two read-only config files", n)
	}
	if strings.Contains(block, "7880:") {
		t.Fatal("the livekit service publishes its signalling port 7880: it is reached only through Caddy")
	}
}

// composeServiceBlock returns the lines of one service under `services:`, or "".
func composeServiceBlock(compose, name string) string {
	var out []string
	in := false
	for _, line := range strings.Split(compose, "\n") {
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(strings.TrimSpace(line), ":") {
			in = strings.TrimSpace(line) == name+":"
			continue
		}
		if line != "" && line[0] != ' ' && line[0] != '#' {
			in = false
		}
		if in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}
