package personalkey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

const (
	directoryTimeout = 5 * time.Second
	// directoryParallel is how many accounts are looked up at once. Further
	// requests wait within their own timeout.
	directoryParallel = 8
	// After a failure of the directory nobody asks it for this long, and after a
	// refusal nobody asks about that account. Only refusals are ever remembered.
	directoryPause = time.Second
	refusalTTL     = 5 * time.Second
	maxRefusals    = 4096

	maxDirectoryAnswer = 1 << 20
	groupPage          = 100
	maxGroupPages      = 10

	// tokenMargin is left of the lifetime of the service token when it is renewed.
	tokenMargin = 10 * time.Second

	// Keycloak names the account behind a client like this.
	serviceAccountPrefix = "service-account-"
)

// KeycloakOptions describe how to look up accounts in the realm of the issuer.
type KeycloakOptions struct {
	Issuer       string // https://id.example.org/realms/docs
	GroupPath    string // full path of the group, for example /kb-readers
	ClientID     string // a client of the same realm which may view users
	ClientSecret string
	// Scopes are requested with the token of that client. Where the audience of
	// the Admin API comes from an optional client scope, it answers 401 without.
	Scopes []string
}

// admin returns the address of the Admin API of the realm.
func (o KeycloakOptions) admin() (string, error) {
	u, err := url.Parse(o.Issuer)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(o.Issuer, "?#%") {
		return "", errors.New("the issuer is not an address")
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme != "https" && (u.Scheme != "http" || !ip.IsLoopback() && u.Hostname() != "localhost") {
		return "", errors.New("the issuer must use HTTPS")
	}
	const marker = "/realms/"
	at := strings.LastIndex(o.Issuer, marker)
	if at < 0 {
		return "", errors.New("the issuer must be a Keycloak realm, such as https://id.example.org/realms/docs")
	}
	realm := o.Issuer[at+len(marker):]
	if realm == "" || realm == "." || realm == ".." || strings.Contains(realm, "/") {
		return "", errors.New("the issuer must end with the name of the realm")
	}
	if realm == "master" {
		return "", errors.New("the master realm is not supported")
	}
	return o.Issuer[:at] + "/admin/realms/" + realm, nil
}

// Validate reports what keeps the options from being used. It quotes no secret.
func (o KeycloakOptions) Validate() error {
	if _, err := o.admin(); err != nil {
		return err
	}
	if !strings.HasPrefix(o.GroupPath, "/") || strings.HasSuffix(o.GroupPath, "/") || strings.Contains(o.GroupPath, "//") ||
		o.GroupPath != strings.TrimSpace(o.GroupPath) {
		return errors.New("the group must be a full path such as /kb-readers")
	}
	if o.ClientID == "" || o.ClientSecret == "" {
		return errors.New("a client and its secret are required")
	}
	for _, scope := range o.Scopes {
		// RFC 6749, 3.3.
		if scope == "" || strings.ContainsFunc(scope, func(r rune) bool { return r <= ' ' || r > '~' || r == '"' || r == '\\' }) {
			return errors.New("a scope of the client is not valid")
		}
	}
	return nil
}

// Keycloak looks accounts up through the Admin REST API.
type Keycloak struct {
	admin  string
	group  string
	client clientcredentials.Config
	http   *http.Client
	slots  *semaphore.Weighted

	pause, refusalTTL time.Duration // fields for tests

	renewal singleflight.Group
	mu      sync.Mutex
	token   string // of the service itself, the only thing which is kept
	expires time.Time
	paused  time.Time            // until then the directory is not asked
	refused map[string]time.Time // until then the subject is not asked about
}

// NewKeycloak builds the directory. It connects on first use.
func NewKeycloak(o KeycloakOptions) (*Keycloak, error) {
	if err := o.Validate(); err != nil {
		return nil, fmt.Errorf("personal keys: %w", err)
	}
	admin, err := o.admin()
	if err != nil {
		return nil, err
	}
	return &Keycloak{
		admin: admin, group: o.GroupPath,
		client: clientcredentials.Config{
			ClientID: o.ClientID, ClientSecret: o.ClientSecret,
			TokenURL: o.Issuer + "/protocol/openid-connect/token", AuthStyle: oauth2.AuthStyleInHeader,
			Scopes: o.Scopes,
		},
		http: &http.Client{
			Timeout: directoryTimeout,
			// The credentials go to the configured realm only.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		slots: semaphore.NewWeighted(directoryParallel), pause: directoryPause, refusalTTL: refusalTTL,
		refused: make(map[string]time.Time),
	}, nil
}

// Check asks for the account and its groups. Everything that is not a clear
// answer refuses.
func (k *Keycloak) Check(parent context.Context, subject string) error {
	if !ValidSubject(subject) {
		return ErrDenied
	}
	if err := k.settled(subject); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, directoryTimeout)
	defer cancel()
	if k.slots.Acquire(ctx, 1) != nil {
		return ErrUnavailable
	}
	defer k.slots.Release(1)
	// Others may have met a failure during the wait.
	if err := k.settled(subject); err != nil {
		return err
	}
	allowed, err := k.lookUp(ctx, subject)
	if err != nil {
		// A caller who left says nothing about the directory.
		if !errors.Is(parent.Err(), context.Canceled) {
			slog.WarnContext(ctx, "account directory unavailable", "reason", failureReason(err))
			k.mu.Lock()
			k.paused = time.Now().Add(k.pause)
			k.mu.Unlock()
		}
		return ErrUnavailable
	}
	if !allowed {
		k.refuse(subject)
		return ErrDenied
	}
	return nil
}

// settled answers without a request where a refusal is still remembered.
func (k *Keycloak) settled(subject string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	if now.Before(k.refused[subject]) {
		return ErrDenied
	}
	if now.Before(k.paused) {
		return ErrUnavailable
	}
	return nil
}

func (k *Keycloak) refuse(subject string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	if len(k.refused) >= maxRefusals {
		for other, until := range k.refused {
			if !now.Before(until) {
				delete(k.refused, other)
			}
		}
	}
	if len(k.refused) < maxRefusals {
		k.refused[subject] = now.Add(k.refusalTTL)
	}
}

// statusError is an answer other than the expected one. The body stays out.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("status %d", int(e)) }

var errToken = errors.New("no service token")

// failureReason names a failure without the text of a library, which can quote
// addresses and answers.
func failureReason(err error) string {
	var status statusError
	switch {
	case errors.As(err, &status):
		return status.Error()
	case errors.Is(err, errToken):
		return "token"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "request"
}

// notShown reports an answer which hides the account from the service. Where the
// service may view the members of the group only, everybody else is forbidden.
// That refuses the owner and says nothing about the state of the directory.
func notShown(ctx context.Context, err error) bool {
	if errors.Is(err, statusError(http.StatusForbidden)) {
		// Refusals of members too point to missing permissions of the service.
		slog.InfoContext(ctx, "account directory forbids the lookup")
		return true
	}
	return errors.Is(err, statusError(http.StatusNotFound))
}

func (k *Keycloak) lookUp(ctx context.Context, subject string) (bool, error) {
	address := k.admin + "/users/" + url.PathEscape(subject)
	var user struct {
		ID             string `json:"id"`
		Username       string `json:"username"`
		Enabled        bool   `json:"enabled"`
		ServiceAccount string `json:"serviceAccountClientId"`
	}
	if err := k.get(ctx, address, &user); err != nil {
		if notShown(ctx, err) {
			return false, nil
		}
		return false, err
	}
	if user.ID != subject || !user.Enabled || user.ServiceAccount != "" ||
		strings.HasPrefix(strings.ToLower(user.Username), serviceAccountPrefix) {
		return false, nil
	}
	for page := range maxGroupPages {
		var groups []struct {
			Path string `json:"path"`
		}
		query := fmt.Sprintf("?briefRepresentation=true&first=%d&max=%d", page*groupPage, groupPage)
		if err := k.get(ctx, address+"/groups"+query, &groups); err != nil {
			if notShown(ctx, err) {
				return false, nil
			}
			return false, err
		}
		for _, group := range groups {
			if group.Path == k.group {
				return true, nil
			}
		}
		if len(groups) < groupPage {
			break
		}
	}
	return false, nil
}

func (k *Keycloak) get(ctx context.Context, address string, out any) error {
	for attempt := 0; ; attempt++ {
		token, err := k.serviceToken(ctx)
		if err != nil {
			return err
		}
		status, err := k.request(ctx, address, token, out)
		if err != nil {
			return err
		}
		switch {
		case status == http.StatusOK:
			return nil
		case status == http.StatusUnauthorized && attempt == 0:
			// The token ended early, for example with a restart of Keycloak.
			k.mu.Lock()
			if k.token == token {
				k.token = ""
			}
			k.mu.Unlock()
		default:
			return statusError(status)
		}
	}
}

func (k *Keycloak) request(ctx context.Context, address, token string, out any) (int, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Accept", "application/json")
	res, err := k.http.Do(r)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxDirectoryAnswer))
	if err != nil || res.StatusCode != http.StatusOK {
		return res.StatusCode, err
	}
	return res.StatusCode, json.Unmarshal(body, out)
}

// serviceToken returns the token of the service, which waiting requests renew
// together.
func (k *Keycloak) serviceToken(ctx context.Context) (string, error) {
	k.mu.Lock()
	token, expires := k.token, k.expires
	k.mu.Unlock()
	if token != "" && time.Now().Before(expires) {
		return token, nil
	}
	renewed := k.renewal.DoChan("token", func() (any, error) {
		// Shared, so it outlives the request which began it. The HTTP client
		// bounds its time.
		fresh, err := k.client.Token(context.WithValue(context.WithoutCancel(ctx), oauth2.HTTPClient, k.http))
		if err != nil || fresh.AccessToken == "" {
			return "", errToken
		}
		k.mu.Lock()
		defer k.mu.Unlock()
		// Without a stated lifetime the token serves this once.
		k.token, k.expires = fresh.AccessToken, fresh.Expiry.Add(-tokenMargin)
		return fresh.AccessToken, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-renewed:
		if r.Err != nil {
			return "", r.Err
		}
		return r.Val.(string), nil
	}
}
