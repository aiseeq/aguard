package cpuwatch

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRemoteSnapshotFailureHasNoFallback(t *testing.T) {
	for _, previous := range []bool{true, false} {
		t.Run(fmt.Sprintf("previous=%v", previous), func(t *testing.T) {
			raw := reviewRemoteSnapshotV2()
			if previous {
				pc, err := ParseRemote([]byte(raw), time.Now())
				if err != nil || pc.UnderloadErr != nil || pc.Underload.Queued != 1 {
					t.Fatalf("first snapshot: %+v %v", pc, err)
				}
			}
			bad := replaceSection(raw, "quiet-until", "ERROR", "")
			pc, err := ParseRemote([]byte(bad), time.Now())
			if err == nil {
				pc.OverloadRatio = DefaultOverloadRatio
			}
			if err != nil || !pc.Over() {
				t.Fatalf("lost Over: %+v %v", pc, err)
			}
			facts, err := pc.Underload, pc.UnderloadErr
			if err == nil || !strings.Contains(err.Error(), "quiet-until") {
				t.Fatalf("want current PC quiet-until error, got facts=%+v err=%v", facts, err)
			}
		})
	}
}
