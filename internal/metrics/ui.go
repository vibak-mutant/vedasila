package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// @metric description Requests to the web interface by route and response status.
	// @metric calculation Increment once when a request below /ui/ has been answered.
	// @label route Handler that answered: page, tree, picture, search, results, found, login, logout, profile, static or other.
	// @label code HTTP response status.
	UIRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mcp_kb_ui_requests_total",
		Help: "Requests to the web interface by route and response status.",
	}, []string{"route", "code"})

	// @metric description Documents that the web interface could not render.
	// @metric calculation Increment when Markdown rendering fails and the source text is shown instead, or a page template cannot be executed.
	// @label repo Source name from the configured REPOS_CONFIG list, empty for a page without a source.
	UIRenderErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mcp_kb_ui_render_errors_total",
		Help: "Pages of the web interface that failed to render.",
	}, []string{"repo"})

	// @metric description Refused sign-in attempts of the web interface and refused confirmations of new personal keys.
	// @metric calculation Increment for each sign-in that is refused, also before the browser goes to the provider, and for each return from the provider that does not confirm a new personal key. A request for a key that is refused before the browser goes to the provider (form, discovery, cookies) or after the confirmation (editor list, directory, limit of keys) is not counted.
	// @label reason Why it was refused: invalid_key, rate_limited, cross_origin, insecure or, through OIDC, oidc_state, oidc_provider, oidc_unavailable, oidc_exchange, oidc_id_token, oidc_access_token, oidc_scope, oidc_group or oidc_cookies. The return for a new personal key gives oidc_login_required, oidc_account, oidc_key_request, rate_limited or one of the OIDC reasons except oidc_state and oidc_cookies.
	UILoginFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mcp_kb_ui_login_failures_total",
		Help: "Refused sign-in attempts of the web interface and refused confirmations of new personal keys by reason.",
	}, []string{"reason"})

	// @metric description Searches made in the web interface by area and outcome.
	// @metric calculation Increment once for each query of the web interface which is not empty.
	// @label scope Search area: operational, research, archive or all.
	// @label outcome What happened: ok, full_text, failed, busy, cancelled or too_long.
	UISearches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mcp_kb_ui_searches_total",
		Help: "Searches of the web interface by area and outcome.",
	}, []string{"scope", "outcome"})

	// @metric description Duration in seconds of the searches which the web interface ran.
	// @metric calculation Observe the time from the start of the search to its answer, without the wait for a free slot.
	// @label outcome What happened: ok, full_text, failed or cancelled.
	UISearchDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mcp_kb_ui_search_duration_seconds",
		Help:    "Duration of searches of the web interface.",
		Buckets: []float64{.05, .1, .25, .5, 1, 2, 5, 10, 30},
	}, []string{"outcome"})
)
