package server

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	swiish "github.com/swii-sh/swii.sh-sdk-go"
)

const DefaultSwiishGateway = "edge.swii.sh:5858"

type publicHTTPSContextKey struct{}

// SwiishOptions configures optional public HTTPS ingress via a swii.sh gateway.
// Empty fields fall back to standard SWIISH_* environment variables.
type SwiishOptions struct {
	Enabled         bool
	EnabledExplicit bool

	GatewayAddr        string
	Org                string
	Domain             string
	NetworkID          string
	AppKey             string
	AuthToken          string
	OIDCToken          string
	OIDCTokenFile      string
	TokenURL           string
	AuthCert           string
	AuthKey            string
	AuthCA             string
	Scheme             string
	Name               string
	TLSEnabled         bool
	TLSEnabledExplicit bool
	SNI                string
	InsecureSkipVerify bool
	InsecureExplicit   bool

	OIDCIssuer       string
	OIDCClientID     string
	OIDCClientSecret string
	OIDCScopes       string
	OIDCRedirectURL  string
	OIDCIDP          string

	AuthPoleURL          string
	AuthPoleOrg          string
	AuthPoleAdminToken   string
	AuthPoleAccessToken  string
	AuthPoleClientID     string
	AuthPoleClientSecret string
	AuthPoleIDP          string
	AuthPoleAllowedIDPs  string
}

func firstNonEmptyEnv(val string, keys ...string) string {
	if s := strings.TrimSpace(val); s != "" {
		return s
	}
	for _, k := range keys {
		if s := strings.TrimSpace(os.Getenv(k)); s != "" {
			return s
		}
	}
	return ""
}

func parseCommaList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseEnvBoolVal(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func resolveSwiishDomainSNI(name, domain string) string {
	dom := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(domain)), ".")
	pName := strings.TrimSpace(name)
	if dom == "" || pName == "" {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(pName), "."+dom) {
		return pName
	}
	return pName + "." + dom
}

// BuildSwiishClientConfig resolves SwiishOptions + SWIISH_* environment variables
// into a validated swiish.Config. The boolean return reports whether
// swiish ingress is enabled.
func BuildSwiishClientConfig(opts SwiishOptions) (swiish.Config, bool, error) {
	gateway := firstNonEmptyEnv(opts.GatewayAddr, "SWIISH_GATEWAY")
	org := firstNonEmptyEnv(opts.Org, "SWIISH_ORG")
	domain := firstNonEmptyEnv(opts.Domain, "SWIISH_DOMAIN")
	networkID := firstNonEmptyEnv(opts.NetworkID, "SWIISH_NETWORK_ID")
	if networkID == "" && org != "" {
		networkID = org
	}
	appKey := firstNonEmptyEnv(opts.AppKey, "SWIISH_APP_KEY")
	token := firstNonEmptyEnv(opts.AuthToken, "SWIISH_AUTH_TOKEN")
	if strings.HasPrefix(token, "swk1.") {
		if appKey == "" {
			appKey = token
		}
		token = ""
	}
	oidcToken := firstNonEmptyEnv(opts.OIDCToken, "SWIISH_OIDC_TOKEN")
	oidcTokenFile := firstNonEmptyEnv(opts.OIDCTokenFile, "SWIISH_OIDC_TOKEN_FILE")
	tokenURL := firstNonEmptyEnv(opts.TokenURL, "SWIISH_TOKEN_URL")
	cert := firstNonEmptyEnv(opts.AuthCert, "SWIISH_AUTH_CERT")
	key := firstNonEmptyEnv(opts.AuthKey, "SWIISH_AUTH_KEY")
	ca := firstNonEmptyEnv(opts.AuthCA, "SWIISH_AUTH_CA")
	scheme := firstNonEmptyEnv(opts.Scheme, "SWIISH_SCHEME")
	name := firstNonEmptyEnv(opts.Name, "SWIISH_PORTAL_NAME")
	sni := firstNonEmptyEnv(opts.SNI, "SWIISH_PORTAL_SNI")

	tlsEnabled := opts.TLSEnabled
	if !tlsEnabled && !opts.TLSEnabledExplicit {
		tlsEnabled = parseEnvBoolVal(os.Getenv("SWIISH_PORTAL_TLS_ENABLED"))
	}

	insecure := opts.InsecureSkipVerify
	if !insecure && !opts.InsecureExplicit {
		insecure = parseEnvBoolVal(os.Getenv("SWIISH_INSECURE_SKIP_VERIFY"))
	}

	hasCreds := appKey != "" || token != "" || oidcToken != "" || oidcTokenFile != "" || (cert != "" && key != "")
	enabled := opts.Enabled
	if opts.EnabledExplicit {
		if !opts.Enabled {
			return swiish.Config{}, false, nil
		}
	} else if name != "" && hasCreds {
		// Auto-enable when SWIISH_PORTAL_NAME + credentials are supplied without explicit RAKDAN_SWIISH=false.
		enabled = true
	}

	if !enabled {
		return swiish.Config{}, false, nil
	}

	if gateway == "" {
		gateway = DefaultSwiishGateway
	}
	if scheme == "" {
		scheme = "http"
	}

	if networkID == "" {
		return swiish.Config{}, true, errors.New("swiish: organization or network ID is required (-swiish-org / SWIISH_ORG or -swiish-network / SWIISH_NETWORK_ID)")
	}
	if name == "" {
		return swiish.Config{}, true, errors.New("swiish: portal name is required (-swiish-name or SWIISH_PORTAL_NAME)")
	}
	if !hasCreds {
		return swiish.Config{}, true, errors.New("swiish: app key (-swiish-app-key / SWIISH_APP_KEY), auth token (-swiish-token / SWIISH_AUTH_TOKEN), OIDC workload token, or mTLS cert/key (-swiish-cert & -swiish-key) is required")
	}

	cfg := swiish.Config{
		GatewayAddr:        gateway,
		Org:                org,
		Domain:             domain,
		NetworkID:          networkID,
		AppKey:             appKey,
		AuthToken:          token,
		OIDCToken:          oidcToken,
		OIDCTokenFile:      oidcTokenFile,
		TokenURL:           tokenURL,
		AuthCert:           cert,
		AuthKey:            key,
		AuthCA:             ca,
		Scheme:             scheme,
		Name:               name,
		InsecureSkipVerify: insecure,
	}

	if sni == "" && domain != "" {
		sni = resolveSwiishDomainSNI(name, domain)
	}
	if tlsEnabled || sni != "" {
		cfg.PortalTLS = &swiish.PortalTLSConfig{
			Enabled: tlsEnabled,
			SNI:     sni,
		}
	}

	oidcIssuer := firstNonEmptyEnv(opts.OIDCIssuer, "SWIISH_OIDC_ISSUER")
	oidcClientID := firstNonEmptyEnv(opts.OIDCClientID, "SWIISH_OIDC_CLIENT_ID")
	oidcSecret := firstNonEmptyEnv(opts.OIDCClientSecret, "SWIISH_OIDC_CLIENT_SECRET")
	oidcScopes := firstNonEmptyEnv(opts.OIDCScopes, "SWIISH_OIDC_SCOPES")
	oidcRedirect := firstNonEmptyEnv(opts.OIDCRedirectURL, "SWIISH_OIDC_REDIRECT_URL")
	oidcIDP := firstNonEmptyEnv(opts.OIDCIDP, "SWIISH_OIDC_IDP")

	if oidcIssuer != "" {
		cfg.OIDC = &swiish.OIDCConfig{
			Issuer:       oidcIssuer,
			ClientID:     oidcClientID,
			ClientSecret: oidcSecret,
			Scopes:       parseCommaList(oidcScopes),
			RedirectURL:  oidcRedirect,
			IDP:          oidcIDP,
		}
	} else {
		apURL := firstNonEmptyEnv(opts.AuthPoleURL, "SWIISH_AUTHPOLE_URL")
		apOrg := firstNonEmptyEnv(opts.AuthPoleOrg, "SWIISH_AUTHPOLE_ORG")
		apAdminToken := firstNonEmptyEnv(opts.AuthPoleAdminToken, "SWIISH_AUTHPOLE_ADMIN_TOKEN")
		apAccessToken := firstNonEmptyEnv(opts.AuthPoleAccessToken, "SWIISH_AUTHPOLE_ACCESS_TOKEN")
		apClientID := firstNonEmptyEnv(opts.AuthPoleClientID, "SWIISH_AUTHPOLE_CLIENT_ID")
		apClientSecret := firstNonEmptyEnv(opts.AuthPoleClientSecret, "SWIISH_AUTHPOLE_CLIENT_SECRET")
		apIDP := firstNonEmptyEnv(opts.AuthPoleIDP, "SWIISH_AUTHPOLE_IDP")
		apAllowedIDPs := firstNonEmptyEnv(opts.AuthPoleAllowedIDPs, "SWIISH_AUTHPOLE_ALLOWED_IDPS")

		if apURL != "" || apOrg != "" || apAdminToken != "" || apAccessToken != "" || apClientID != "" {
			cfg.AuthPole = &swiish.AuthPoleConfig{
				URL:          apURL,
				Organization: apOrg,
				AdminToken:   apAdminToken,
				AccessToken:  apAccessToken,
				ClientID:     apClientID,
				ClientSecret: apClientSecret,
				IDP:          apIDP,
				AllowedIDPs:  parseCommaList(apAllowedIDPs),
			}
		}
	}

	return cfg, true, nil
}

// FormatSwiishPublicURL returns the public URL served by the swii.sh gateway for cfg.
func FormatSwiishPublicURL(cfg swiish.Config) string {
	scheme := strings.TrimSpace(cfg.Scheme)
	if scheme == "" {
		scheme = "http"
	}

	host := ""
	if cfg.PortalTLS != nil && strings.TrimSpace(cfg.PortalTLS.SNI) != "" {
		host = strings.TrimSpace(cfg.PortalTLS.SNI)
	}
	if host == "" {
		host = resolveSwiishDomainSNI(cfg.Name, cfg.Domain)
	}
	if host == "" {
		name := strings.TrimSpace(cfg.Name)
		if strings.Contains(name, ".") {
			host = name
		} else if name != "" {
			label := name
			if org := strings.TrimSpace(cfg.Org); org != "" {
				label = name + "." + org
			}
			if gwHost, _, err := net.SplitHostPort(strings.TrimSpace(cfg.GatewayAddr)); err == nil && gwHost != "" && net.ParseIP(gwHost) == nil {
				gwHost = strings.TrimPrefix(gwHost, "edge.")
				host = label + "." + gwHost
			} else {
				host = label
			}
		}
	}

	if host == "" {
		return ""
	}
	switch strings.ToLower(scheme) {
	case "http", "tls":
		return "https://" + host
	default:
		return scheme + "://" + host
	}
}

// SwiishAuthMode describes the active authentication mode on the swii.sh public listener.
func SwiishAuthMode(cfg swiish.Config, basicUser, basicPass string) string {
	switch {
	case cfg.OIDC != nil:
		return "oidc"
	case cfg.AuthPole != nil:
		return "authpole"
	case basicUser != "" && basicPass != "":
		return "basic_auth"
	default:
		return "open"
	}
}

// WrapSwiishHandler wraps the application handler for requests arriving over swii.sh:
//   - Marks public HTTPS requests in context when the portal scheme is http/tls so
//     Spotify OAuth callback URLs resolve to https://<public-host>/callback.
//   - When OIDC or Auth Pole is configured, enforces a verified swii.sh identity proof
//     (swiish.RequestIdentity) and skips redundant HTTP Basic Auth prompts.
//   - Otherwise falls back to HTTP Basic Auth when basicUser/basicPass are configured.
func WrapSwiishHandler(next http.Handler, cfg swiish.Config, basicUser, basicPass string) http.Handler {
	protected := next
	if cfg.OIDC != nil || cfg.AuthPole != nil {
		protected = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := swiish.RequestIdentity(r)
			if !ok || strings.TrimSpace(id.UserID) == "" {
				http.Error(w, "Unauthorized: verified swii.sh identity required", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	} else {
		protected = WrapBasicAuth(next, basicUser, basicPass)
	}

	scheme := strings.ToLower(strings.TrimSpace(cfg.Scheme))
	isPublicHTTPS := scheme == "" || scheme == "http" || scheme == "tls"

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublicHTTPS {
			r = r.WithContext(WithPublicHTTPS(r.Context()))
		}
		protected.ServeHTTP(w, r)
	})
}

// WithPublicHTTPS marks ctx as originating from a TLS-terminating public ingress.
func WithPublicHTTPS(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicHTTPSContextKey{}, true)
}

func contextHasPublicHTTPS(ctx context.Context) bool {
	v, _ := ctx.Value(publicHTTPSContextKey{}).(bool)
	return v
}

// RunSwiishWithRetry runs swiish.ListenAndServeHTTP and retries transient failures
// with exponential backoff until ctx is canceled so WAN blips do not interrupt local audio.
func RunSwiishWithRetry(ctx context.Context, cfg swiish.Config, handler http.Handler, logger *slog.Logger) error {
	if logger != nil {
		cfg.Logger = logger
	}
	backoff := 2 * time.Second
	const maxBackoff = 30 * time.Second

	for {
		attemptStart := time.Now()
		err := swiish.ListenAndServeHTTP(ctx, cfg, handler)
		if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return nil
		}
		if time.Since(attemptStart) > maxBackoff {
			backoff = 2 * time.Second
		}
		log.Printf("[swiish] public ingress disconnected (%v); retrying in %s", err, backoff)

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}
