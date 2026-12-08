package security

import (
	"context"
	"testing"
)

func TestNFR007ZeroLeakCanarySecurityAudit(t *testing.T) {
	rep, err := RunCanaryZeroLeakAudit(context.Background())
	if err != nil {
		t.Fatalf("RunCanaryZeroLeakAudit failed: %v", err)
	}
	if !rep.NFR007Passed || rep.LeaksFound != 0 || rep.TotalSurfaces != 6 {
		t.Fatalf("NFR-007 canary zero-leak audit failed: %+v", rep)
	}
	for _, s := range rep.Surfaces {
		if !s.Passed || s.LeaksFound != 0 {
			t.Fatalf("surface %q leaked canaries: %+v", s.Surface, s)
		}
	}
}
