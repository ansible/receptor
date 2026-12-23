package mesh

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/ansible/receptor/pkg/workceptor"
	"github.com/ansible/receptor/tests/utils"
)

// TestKubeAPIStreamTimeout exercises the recoverable-EOF path in
// pkg/workceptor/kubernetes.go (KubeLoggingWithReconnect): kubelet's HTTP
// server closes the log stream once its ReadTimeout/WriteTimeout elapses
// (4 * 60 * time.Minute upstream), and the workceptor must re-attach the
// log stream without losing output.
//
// This test is only meaningful against a kind cluster whose kubelet has been
// patched with a very short timeout (`make kubelet-patch`), so it is skipped
// unless KUBELET_PATCHED=1 is set. `make test-kubelet-timeout` wires
// everything together.
func TestKubeAPIStreamTimeout(t *testing.T) {
	if os.Getenv("KUBELET_PATCHED") != "1" {
		t.Skip("KUBELET_PATCHED=1 not set - run `make test-kubelet-timeout` to run this test against a patched kubelet")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	m, controller, unitID := submitRuntimeKubeWork(ctx, t, "echolong", "testdata/long-running-pod.yml")
	defer m.Destroy()

	// Assert the timeout was actually exercised rather than the work simply
	// passing: the workceptor logs a recoverable EOF whenever kubelet closes
	// the stream while the container is still running. The pod runs for 30
	// seconds while the patched kubelet timeout is ~5s, so the marker must
	// appear while the work is still Running - a normal-completion EOF (which
	// the workceptor logs with the same marker) would only appear once the
	// container terminated, so this fails against an unpatched kubelet.
	eofCtx, eofCancel := context.WithTimeout(ctx, 60*time.Second)
	defer eofCancel()
	if !utils.CheckUntilTimeout(eofCtx, 20*time.Millisecond, func() bool {
		if !m.LogWriter.Contains("Detected EOF Error") {
			return false
		}
		status, err := controller.GetWorkStatus(unitID)
		if err != nil {
			t.Fatal(err, m.GetDataDir())
		}
		if status.State != workceptor.WorkStateRunning {
			t.Fatalf("expected work %s still running at the first recoverable EOF, got state %s",
				unitID, workceptor.WorkStateToString(status.State))
		}

		return true
	}) {
		t.Fatalf("timed out waiting for a recoverable EOF while work was still running; logs:\n%s", m.LogWriter.String())
	}

	if err := controller.AssertWorkSucceeded(ctx, unitID); err != nil {
		t.Fatal(err, m.GetDataDir())
	}

	// The pod emits one line per second for 30 seconds, which must span
	// multiple patched kubelet stream timeouts (~5s each) and therefore
	// multiple log stream re-attachments. Lines emitted after the first EOF
	// (line 6 onwards) can only arrive through a re-attached stream, so no
	// output may be lost.
	var expected []byte
	for i := 1; i <= 30; i++ {
		expected = append(expected, []byte(fmt.Sprintf("line %d\n", i))...)
	}
	if err := controller.AssertWorkResults(unitID, expected); err != nil {
		t.Fatal(err, m.GetDataDir())
	}
}
