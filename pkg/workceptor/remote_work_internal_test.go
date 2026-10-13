package workceptor

import "testing"

// TestRemoteUnitFallbackLogger covers the defensive logger fallback used when a
// remoteUnit is built without a logger and without a Workceptor. The public
// constructor always supplies a logger, so this path needs white-box access.
func TestRemoteUnitFallbackLogger(t *testing.T) {
	rw := &remoteUnit{BaseWorkUnitForWorkUnit: &BaseWorkUnit{}}

	if got := rw.baseLogger(); got == nil {
		t.Error("expected a fallback logger")
	}
	if got := rw.loggerFor(""); got == nil {
		t.Error("expected a fallback logger for an empty remote node")
	}
}
