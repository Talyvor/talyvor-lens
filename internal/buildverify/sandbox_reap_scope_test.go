package buildverify

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestSandboxTestReap_LeavesOtherVerifiersAlone — B43.64. A plain `go test ./...` (CI passes -p 1, a
// developer usually does not) runs packages at the same time against ONE docker daemon, and
// internal/attest runs this sandbox too. A test reaper here that force-removed every sandbox container
// also killed attest's in-flight `go version` container (exit 137), and attest then failed with "could
// not determine the sandbox toolchain version". A test's cleanup removes only its own Verifier's containers.
func TestSandboxTestReap_LeavesOtherVerifiersAlone(t *testing.T) {
	other := requireSandbox(t) // stands in for another package's Verifier: production prefix
	mine := requireTestSandbox(t)

	type result struct {
		exit int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		exit, _, err := other.runContained(context.Background(), validGoMod(t), []string{"sh", "-c", "sleep 6"})
		done <- result{exit, err}
	}()

	// Wait for the other run's container to be up, then run this test's cleanup.
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(runningContainerNames(t), sandboxContainerPrefix) {
		if time.Now().After(deadline) {
			t.Fatal("the other verifier's container never started")
		}
		time.Sleep(200 * time.Millisecond)
	}
	reapOwn(t, mine)

	if r := <-done; r.err != nil || r.exit != 0 {
		t.Fatalf("a test's cleanup removed another verifier's running sandbox container (exit %d, err %v)", r.exit, r.err)
	}
}
