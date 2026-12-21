package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// @metric description UTC Unix time of the most recent completed functional search check.
	// @metric calculation Set at the end of every scheduled check, including failures. Zero before the first run.
	SmokeCompletion = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "mcp_kb_smoke_last_completion_timestamp_seconds",
		Help: "Unix time of the last completed scheduled functional check, including failures.",
	})
	// @metric description Whether the most recent scheduled functional search check failed.
	// @metric calculation One for a failure and zero for success. Read with the completion timestamp.
	SmokeFailed = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "mcp_kb_smoke_last_failed",
		Help: "One if the last completed scheduled functional check failed, otherwise zero.",
	})
)
