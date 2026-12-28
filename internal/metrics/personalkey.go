package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// @metric description Checks of personal access keys sent to /mcp by outcome.
// @metric calculation Increment once for each request to /mcp which carries a personal access key.
// @label outcome What happened: ok, conflict, malformed, unknown, expired, revoked, denied (the directory refused the owner, or the key has the scope edit and its owner is no longer a listed editor; the log tells them apart by reason), unavailable or cancelled.
var PersonalKeyChecks = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "mcp_kb_personal_key_checks_total",
	Help: "Checks of personal access keys by outcome.",
}, []string{"outcome"})
