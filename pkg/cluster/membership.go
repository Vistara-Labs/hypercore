package cluster

import (
	"github.com/hashicorp/serf/serf"
	"time"
)

// The same event loop handles graceful leave and failure-detector notifications.
// It consumes only local membership events; user-event payloads cannot schedule work.
func dispatchClusterEvents(events <-chan serf.Event, self string, recovery *recoveryTable, forward func(serf.Event)) {
	for event := range events {
		switch event.EventType() {
		case serf.EventMemberLeave, serf.EventMemberFailed:
			if e, ok := event.(serf.MemberEvent); ok && recovery != nil {
				for _, m := range e.Members {
					if m.Name != self {
						recovery.member(m.Name, time.Now(), true)
					}
				}
			}
		default:
			forward(event)
		}
	}
}
