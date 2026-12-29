package main

import (
	"strings"

	"github.com/aiseeq/aguard/internal/guide"
	"github.com/aiseeq/aguard/internal/queue"
	"github.com/aiseeq/aguard/internal/remotebroken"
)

func queueGuideKind(kind string) guide.Kind {
	switch kind {
	case queue.KindCrit:
		return "queue.crit"
	case queue.KindCritCopy:
		return "queue.crit_copy"
	case queue.KindHigh:
		return "queue.high"
	case queue.KindHighAdmin:
		return "queue.high_admin"
	case queue.KindWake:
		return "queue.wake"
	case queue.KindWakeRearm:
		return "queue.wake_rearm"
	case queue.KindWakeStuck:
		return "queue.wake_stuck"
	case queue.KindWakeAdmin:
		return "queue.wake_admin"
	case queue.KindBack, queue.KindCardClosed:
		return "queue.back"
	case queue.KindBackLost:
		return "queue.back_lost"
	case queue.KindCancel:
		return "queue.cancel"
	case queue.KindCancelLost:
		return "queue.cancel_lost"
	case queue.KindCancelUnknown:
		return "queue.cancel_unknown"
	case queue.KindUnreachable:
		return "queue.unreachable"
	case queue.KindStalled:
		return "queue.stalled"
	case queue.KindStalledAdmin:
		return "queue.stalled_admin"
	default:
		return "queue.other"
	}
}

func claudeTmpGuideKind() guide.Kind { return "claude_tmp.failure" }

func bgtaskGuideKind(auto bool, wait string) guide.Kind {
	switch {
	case auto:
		return "bgtask.stalled"
	case wait != "":
		return "bgtask.wait"
	default:
		return "bgtask.other"
	}
}

func sigguardGuideKind(unparsed bool) guide.Kind {
	if unparsed {
		return "sigguard.unparsed"
	}
	return "sigguard.denied"
}

func codexGuideKind() guide.Kind {
	return "codex.rejected"
}

func remoteGuideKind(n remotebroken.Notice) guide.Kind {
	switch {
	case n.Summary:
		return "remote.summary"
	case strings.HasPrefix(n.Key, "first:"):
		return "remote.copy"
	case n.Key != "":
		return "remote.owner"
	default:
		return "remote.other"
	}
}

func nightGuideKind(key string) guide.Kind {
	switch {
	case strings.HasPrefix(key, "dream-pause:"):
		return "night.dream_pause"
	case strings.HasPrefix(key, "digest:"):
		return "night.digest"
	case strings.HasPrefix(key, "trust:"):
		return "night.trust"
	case strings.HasPrefix(key, "dream-night:"):
		return "night.dream_run"
	default:
		return "night.other"
	}
}
