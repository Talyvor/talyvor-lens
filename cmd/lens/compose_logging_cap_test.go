package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// B43.44: Docker's json-file driver keeps every line forever unless the service caps it. On 30 Nov
// 2026 Track's and Docs' logs reached about 27 GB each and filled the production disk. Every
// service in docker-compose.yaml must use the x-logging anchor, and the anchor must cap the logs.

var (
	composeServiceRE = regexp.MustCompile(`^  ([a-z][a-z0-9_-]*):\s*$`)
	composeLoggingRE = regexp.MustCompile(`^    logging: \*default-logging\s*$`)
)

// uncappedServices returns, in file order, the services under `services:` that do not use the
// default-logging anchor.
func uncappedServices(compose string) []string {
	var missing []string
	current, capped, inServices := "", false, false
	flush := func() {
		if current != "" && !capped {
			missing = append(missing, current)
		}
		current, capped = "", false
	}
	for _, line := range strings.Split(compose, "\n") {
		if line != "" && line[0] != ' ' && line[0] != '#' {
			flush()
			inServices = strings.HasPrefix(line, "services:")
			continue
		}
		if !inServices {
			continue
		}
		if m := composeServiceRE.FindStringSubmatch(line); m != nil {
			flush()
			current = m[1]
			continue
		}
		if composeLoggingRE.MatchString(line) {
			capped = true
		}
	}
	flush()
	return missing
}

// loggingAnchor returns the indented body of the top-level `x-logging: &default-logging` block.
func loggingAnchor(compose string) string {
	var body []string
	in := false
	for _, line := range strings.Split(compose, "\n") {
		if strings.HasPrefix(line, "x-logging: &default-logging") {
			in = true
			continue
		}
		if in {
			if line != "" && line[0] != ' ' {
				break
			}
			body = append(body, strings.TrimSpace(line))
		}
	}
	return strings.Join(body, "\n")
}

func TestComposeCapsEveryServicesLogs(t *testing.T) {
	uncapped := "services:\n  a:\n    image: x\n    logging: *default-logging\n  b:\n    image: y\nvolumes:\n  pgdata:\n"
	if got := uncappedServices(uncapped); len(got) != 1 || got[0] != "b" {
		t.Fatalf("the check must name a service without a logging cap: got %v, want [b]", got)
	}

	raw, err := os.ReadFile(filepath.Join(repoRootT(t), "docker-compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	compose := string(raw)
	anchor := loggingAnchor(compose)
	for _, want := range []string{"driver: json-file", `max-size: "50m"`, `max-file: "3"`} {
		if !strings.Contains(anchor, want) {
			t.Errorf("x-logging &default-logging must set %s; anchor body:\n%s", want, anchor)
		}
	}
	if got := uncappedServices(compose); len(got) > 0 {
		t.Errorf("services without `logging: *default-logging` (Docker keeps their logs forever): %v", got)
	}
}
