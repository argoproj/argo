package sso

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/argoproj/argo-workflows/v4/config"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1 "k8s.io/client-go/kubernetes/typed/core/v1"

	authcookie "github.com/argoproj/argo-workflows/v4/server/auth/cookie"
	"github.com/argoproj/argo-workflows/v4/server/auth/types"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	pkgrand "github.com/argoproj/argo-workflows/v4/util/rand"
)

const (
	Prefix                              = "Bearer v2:"
	issuer                              = "argo-server"                // the JWT issuer
	secretName                          = "sso"                        // where we store SSO secret
	cookieEncryptionPrivateKeySecretKey = "cookieEncryptionPrivateKey" // the key name for the private key in the secret
)

// Copied from https://github.com/oauth2-proxy/oauth2-proxy/blob/ab448cf38e7c1f0740b3cc2448284775e39d9661/pkg/app/redirect/validator.go#L14-L16
// Used to check final redirects are not susceptible to open redirects.
// Matches //, /\ and both of these with whitespace in between (eg / / or / \).
var invalidRedirectRegex = regexp.MustCompile(`[/\\](?:[\s\v]*|\.{1,2})[/\\]`)

type Interface interface {
	Authorize(authorization string) (*types.Claims, error)
	// AuthorizeBearer verifies authorization if it is a JWT from the configured issuer
	AuthorizeBearer(ctx context.Context, authorization string) (claims *types.Claims, handled bool, err error)
	HandleRedirect(writer http.ResponseWriter, request *http.Request)
	HandleCallback(writer http.ResponseWriter, request *http.Request)
	IsRBACEnabled() bool
	LogoutURL() string
	LogoutRedirectURL() string
	ClientID() string
}

var _ Interface = &sso{}

type Config = config.SSOConfig

type sso struct {
	config            *oauth2.Config
	logoutURL         string
	logoutRedirectURL string
	issuer            string
	idTokenVerifier   *oidc.IDTokenVerifier
	httpClient        *http.Client
	baseHRef          string
	secure            bool
	encryptionKey     []byte
	encrypter         jose.Encrypter
	rbacConfig        *config.RBACConfig
	expiry            time.Duration
	customClaimName   string
	userInfoPath      string
	filterGroupsRegex []*regexp.Regexp
	logger            logging.Logger
	bearerVerifier    *oidc.IDTokenVerifier
	bearerIssuer      string
	bearerAudiences   []string
}

// LogoutURL returns the OIDC end-session endpoint discovered from the provider.
func (s *sso) LogoutURL() string {
	return s.logoutURL
}

// LogoutRedirectURL returns the configured post-logout redirect URL.
func (s *sso) LogoutRedirectURL() string {
	return s.logoutRedirectURL
}

// ClientID returns the OIDC client identifier used by the SSO configuration.
func (s *sso) ClientID() string {
	return s.config.ClientID
}

func (s *sso) IsRBACEnabled() bool {
	return s.rbacConfig.IsEnabled()
}

// Abstract methods of oidc.Provider that our code uses into an interface. That
// will allow us to implement a stub for unit testing.  If you start using more
// oidc.Provider methods in this file, add them here and provide a stub
// implementation in test.
type providerInterface interface {
	Endpoint() oauth2.Endpoint
	Verifier(config *oidc.Config) *oidc.IDTokenVerifier
	Claims(v any) error
}

type providerFactory func(ctx context.Context, issuer string) (providerInterface, error)

func providerFactoryOIDC(ctx context.Context, issuer string) (providerInterface, error) {
	return oidc.NewProvider(ctx, issuer)
}

func New(ctx context.Context, c Config, secretsIf corev1.SecretInterface, baseHRef string, secure bool) (Interface, error) {
	return newSso(ctx, providerFactoryOIDC, c, secretsIf, baseHRef, secure)
}

func newSso(
	ctx context.Context,
	factory providerFactory,
	c Config,
	secretsIf corev1.SecretInterface,
	baseHRef string,
	secure bool,
) (Interface, error) {
	baseHRef = authcookie.NormalizePath(baseHRef)
	if c.Issuer == "" {
		return nil, fmt.Errorf("issuer empty")
	}
	if c.ClientID.Name == "" || c.ClientID.Key == "" {
		return nil, fmt.Errorf("clientID empty")
	}
	if c.ClientSecret.Name == "" || c.ClientSecret.Key == "" {
		return nil, fmt.Errorf("clientSecret empty")
	}
	clientSecretObj, err := secretsIf.Get(ctx, c.ClientSecret.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	// Create http client
	httpClientConfig := HTTPClientConfig{
		InsecureSkipVerify: c.InsecureSkipVerify,
		RootCA:             c.RootCA,
	}
	httpClient, err := createHTTPClient(httpClientConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP client: %w", err)
	}

	oidcContext := oidc.ClientContext(ctx, httpClient)
	// Some offspec providers like Azure, Oracle IDCS have oidc discovery url different from issuer url which causes issuerValidation to fail
	// This providerCtx will allow the Verifier to succeed if the alternate/alias URL is in the config
	if c.IssuerAlias != "" {
		oidcContext = oidc.InsecureIssuerURLContext(oidcContext, c.IssuerAlias)
	}

	provider, err := factory(oidcContext, c.Issuer)
	if err != nil {
		return nil, err
	}
	// Claims is implemented by oidc.Provider and contains the discovery
	// metadata, including the optional end_session_endpoint.
	var providerMetadata struct {
		EndSessionEndpoint string `json:"end_session_endpoint"`
		JWKSURI            string `json:"jwks_uri"`
	}
	var logoutURL string
	claimsErr := provider.Claims(&providerMetadata)
	if claimsErr == nil {
		logoutURL = providerMetadata.EndSessionEndpoint
	} else {
		logging.RequireLoggerFromContext(ctx).WithError(claimsErr).Warn(ctx, "Failed to read OIDC provider metadata; provider logout disabled")
	}
	var clientIDObj *apiv1.Secret
	if c.ClientID.Name == c.ClientSecret.Name {
		clientIDObj = clientSecretObj
	} else {
		clientIDObj, err = secretsIf.Get(ctx, c.ClientID.Name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
	}
	generatedKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("failed to generate key: %w", err)
	}
	// whoa - are you ignoring errors - yes - we don't care if it fails -
	// if it fails, then the get will fail, and the pod restart
	// it may fail due to race condition with another pod - which is fine,
	// when it restart it'll get the new key
	_, err = secretsIf.Create(ctx, &apiv1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName},
		Data:       map[string][]byte{cookieEncryptionPrivateKeySecretKey: x509.MarshalPKCS1PrivateKey(generatedKey)},
	}, metav1.CreateOptions{})
	isSecretAlreadyExists := false
	if err != nil {
		isSecretAlreadyExists = apierr.IsAlreadyExists(err)
		if !isSecretAlreadyExists {
			return nil, fmt.Errorf("failed to create secret: %w", err)
		}
	}
	secret, err := secretsIf.Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to read secret: %w", err)
	}
	privateKey, err := x509.ParsePKCS1PrivateKey(secret.Data[cookieEncryptionPrivateKeySecretKey])
	if err != nil {
		if isSecretAlreadyExists {
			return nil, fmt.Errorf("failed to parse private key. If you have already defined a Secret named %s, delete it and retry: %w", secretName, err)
		}
		return nil, fmt.Errorf("failed to parse private key: %w", err)
	}

	clientID := clientIDObj.Data[c.ClientID.Key]
	if clientID == nil {
		return nil, fmt.Errorf("key %s missing in secret %s", c.ClientID.Key, c.ClientID.Name)
	}
	clientSecret := clientSecretObj.Data[c.ClientSecret.Key]
	if clientSecret == nil {
		return nil, fmt.Errorf("key %s missing in secret %s", c.ClientSecret.Key, c.ClientSecret.Name)
	}
	config := &oauth2.Config{
		ClientID:     string(clientID),
		ClientSecret: string(clientSecret),
		RedirectURL:  c.RedirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       append(c.Scopes, oidc.ScopeOpenID),
	}
	idTokenVerifier := provider.Verifier(&oidc.Config{ClientID: config.ClientID})
	// The server both mints and verifies these tokens, so symmetric AEAD is
	// sufficient: encryption with A256GCM also authenticates, and go-jose v4
	// only permits encrypt-only JWTs with symmetric algorithms. Asymmetric
	// encryption needed a nested signature, which pushed the cookie over the
	// 4KB browser limit (https://github.com/argoproj/argo-workflows/issues/16744).
	// The AES key is derived from the RSA key already stored in the secret so
	// that existing installations don't need a secret migration.
	encryptionKey := sha256.Sum256(x509.MarshalPKCS1PrivateKey(privateKey))
	encrypter, err := jose.NewEncrypter(jose.A256GCM, jose.Recipient{Algorithm: jose.DIRECT, Key: encryptionKey[:]}, &jose.EncrypterOptions{Compression: jose.DEFLATE})
	if err != nil {
		return nil, fmt.Errorf("failed to create JWT encrypter: %w", err)
	}

	var filterGroupsRegex []*regexp.Regexp
	if len(c.FilterGroupsRegex) > 0 {
		for _, regex := range c.FilterGroupsRegex {
			compiledRegex, err := regexp.Compile(regex)
			if err != nil {
				return nil, fmt.Errorf("failed to compile sso.filterGroupRegex: %s %w", regex, err)
			}
			filterGroupsRegex = append(filterGroupsRegex, compiledRegex)
		}
	}

	var bearerVerifier *oidc.IDTokenVerifier
	var bearerIssuer string
	var bearerAudiences []string
	if c.IsBearerTokenEnabled() {
		if claimsErr != nil {
			return nil, fmt.Errorf("sso.bearerToken requires the provider's metadata: %w", claimsErr)
		}
		if providerMetadata.JWKSURI == "" {
			return nil, fmt.Errorf("sso.bearerToken requires the provider's jwks_uri")
		}
		// id_token_signing_alg_values_supported describes ID tokens, not access tokens; the key type binds the algorithm
		algs := make([]string, len(asymmetricSigningAlgs))
		for i, alg := range asymmetricSigningAlgs {
			algs[i] = string(alg)
		}
		bearerIssuer = cmp.Or(c.IssuerAlias, c.Issuer)
		// the audience is checked against allowedAudiences in verifyBearer
		bearerVerifier = oidc.NewVerifier(bearerIssuer, newJWKSKeySet(providerMetadata.JWKSURI, httpClient), &oidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: algs})
		bearerAudiences = c.BearerToken.AllowedAudiences
		if len(bearerAudiences) == 0 {
			bearerAudiences = []string{config.ClientID}
		}
	}

	lf := logging.Fields{"redirectUrl": config.RedirectURL, "logoutRedirectUrl": c.LogoutRedirectURL, "issuer": c.Issuer, "issuerAlias": "DISABLED", "clientId": c.ClientID, "scopes": config.Scopes, "insecureSkipVerify": c.InsecureSkipVerify, "filterGroupsRegex": c.FilterGroupsRegex, "rootCA": c.RootCA}
	if c.IssuerAlias != "" {
		lf["issuerAlias"] = c.IssuerAlias
	}
	if bearerVerifier != nil {
		lf["bearerTokenAudiences"] = bearerAudiences
	}
	logger := logging.RequireLoggerFromContext(ctx).WithFields(lf)
	logger.Info(ctx, "SSO configuration")

	return &sso{
		config:            config,
		logoutURL:         logoutURL,
		logoutRedirectURL: c.LogoutRedirectURL,
		idTokenVerifier:   idTokenVerifier,
		baseHRef:          baseHRef,
		httpClient:        httpClient,
		secure:            secure,
		encryptionKey:     encryptionKey[:],
		encrypter:         encrypter,
		rbacConfig:        c.RBAC,
		expiry:            c.GetSessionExpiry(),
		customClaimName:   c.CustomGroupClaimName,
		userInfoPath:      c.UserInfoPath,
		issuer:            c.Issuer,
		filterGroupsRegex: filterGroupsRegex,
		logger:            logger,
		bearerVerifier:    bearerVerifier,
		bearerIssuer:      bearerIssuer,
		bearerAudiences:   bearerAudiences,
	}, nil
}

func (s *sso) HandleRedirect(w http.ResponseWriter, r *http.Request) {
	finalRedirectURL := r.URL.Query().Get("redirect")
	if !isValidFinalRedirectURL(finalRedirectURL) {
		finalRedirectURL = s.baseHRef
	}
	state, err := pkgrand.String(10)
	if err != nil {
		s.logger.WithError(err).Error(r.Context(), "failed to create state")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     state,
		Value:    finalRedirectURL,
		Expires:  time.Now().Add(3 * time.Minute),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.secure,
	})

	redirectOption := oauth2.SetAuthURLParam("redirect_uri", s.getRedirectURL(r))
	http.Redirect(w, r, s.config.AuthCodeURL(state, redirectOption), http.StatusFound)
}

func (s *sso) HandleCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	state := r.URL.Query().Get("state")
	cookie, err := r.Cookie(state)
	http.SetCookie(w, &http.Cookie{Name: state, MaxAge: 0})
	if err != nil {
		s.logger.WithError(err).Error(r.Context(), "failed to get cookie")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	redirectOption := oauth2.SetAuthURLParam("redirect_uri", s.getRedirectURL(r))
	// Use sso.httpClient in order to respect TLSOptions
	oauth2Context := context.WithValue(ctx, oauth2.HTTPClient, s.httpClient)
	oauth2Token, err := s.config.Exchange(oauth2Context, r.URL.Query().Get("code"), redirectOption)
	if err != nil {
		s.logger.WithError(err).Error(r.Context(), "failed to get oauth2Token by using code from the oauth2 server")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	rawIDToken, ok := oauth2Token.Extra("id_token").(string)
	if !ok {
		s.logger.Error(r.Context(), "failed to extract id_token from the response")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	idToken, err := s.idTokenVerifier.Verify(ctx, rawIDToken)
	if err != nil {
		s.logger.WithError(err).Error(r.Context(), "failed to verify the id token issued")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	c := &types.Claims{}
	if claimsErr := idToken.Claims(c); claimsErr != nil {
		s.logger.WithError(claimsErr).Error(r.Context(), "failed to get claims from the id token")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	groups, err := s.groupsFromClaims(c)
	if err != nil {
		s.logger.Warn(ctx, err.Error())
	}
	// Some SSO implementations (Okta) require a call to
	// the OIDC user info path to get attributes like groups
	if s.userInfoPath != "" {
		groups, err = c.GetUserInfoGroups(ctx, s.httpClient, oauth2Token.AccessToken, s.issuer, s.userInfoPath)
		if err != nil {
			s.logger.WithField("userInfoPath", s.userInfoPath).WithError(err).Error(r.Context(), "failed to get groups claim from the given userInfoPath")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	groups = s.filterGroups(groups)
	argoClaims := &types.Claims{
		Claims: jwt.Claims{
			Issuer:  issuer,
			Subject: c.Subject,
			Expiry:  jwt.NewNumericDate(time.Now().Add(s.expiry)),
		},
		Groups:                  groups,
		Email:                   c.Email,
		EmailVerified:           c.EmailVerified,
		Name:                    c.Name,
		ServiceAccountName:      c.ServiceAccountName,
		PreferredUsername:       c.PreferredUsername,
		ServiceAccountNamespace: c.ServiceAccountNamespace,
	}
	raw, err := jwt.Encrypted(s.encrypter).Claims(argoClaims).Serialize()
	if err != nil {
		s.logger.WithError(err).Error(r.Context(), "failed to encrypt and serialize the jwt token")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	value := Prefix + raw
	s.logger.Debug(r.Context(), "handing oauth2 callback")
	authcookie.SetAuthCookie(w, value, s.baseHRef, time.Now().Add(s.expiry), s.secure)

	finalRedirectURL := cookie.Value
	if !isValidFinalRedirectURL(cookie.Value) {
		finalRedirectURL = s.baseHRef
	}
	http.Redirect(w, r, finalRedirectURL, http.StatusFound)
}

// isValidFinalRedirectURL checks whether the final redirect URL is safe.
//
// We only allow path-absolute-URL strings (e.g. /foo/bar), as defined in the
// WHATWG URL standard and RFC 3986:
// https://url.spec.whatwg.org/#path-absolute-url-string
// https://datatracker.ietf.org/doc/html/rfc3986#section-4.2
//
// It's not sufficient to only refer to RFC3986 for this validation logic
// because modern browsers will convert back slashes (\) to forward slashes (/)
// and will interprete percent-encoded bytes.
//
// We used to use absolute redirect URLs and would validate the scheme and host
// match the request scheme and host, but this led to problems when Argo is
// behind a TLS termination proxy, since the redirect URL would have the scheme
// "https" while the request scheme would be "http"
// (see https://github.com/argoproj/argo-workflows/issues/13031).
func isValidFinalRedirectURL(redirect string) bool {
	// Copied from https://github.com/oauth2-proxy/oauth2-proxy/blob/ab448cf38e7c1f0740b3cc2448284775e39d9661/pkg/app/redirect/validator.go#L47
	return strings.HasPrefix(redirect, "/") && !strings.HasPrefix(redirect, "//") && !invalidRedirectRegex.MatchString(redirect)
}

// authorize verifies a bearer token and pulls user information form the claims.
func (s *sso) Authorize(authorization string) (*types.Claims, error) {
	tok, err := jwt.ParseEncrypted(strings.TrimPrefix(authorization, Prefix), []jose.KeyAlgorithm{jose.DIRECT}, []jose.ContentEncryption{jose.A256GCM})
	if err != nil {
		return nil, fmt.Errorf("failed to parse encrypted token: %w", err)
	}

	c := &types.Claims{}
	if err := tok.Claims(s.encryptionKey, c); err != nil {
		return nil, fmt.Errorf("failed to decrypt token: %w", err)
	}

	if err := c.Validate(jwt.Expected{Issuer: issuer}); err != nil {
		return nil, fmt.Errorf("failed to validate claims: %w", err)
	}
	return c, nil
}

func (s *sso) groupsFromClaims(c *types.Claims) ([]string, error) {
	if s.customClaimName == "" {
		return c.Groups, nil
	}
	return c.GetCustomGroup(s.customClaimName)
}

func (s *sso) filterGroups(groups []string) []string {
	if len(s.filterGroupsRegex) == 0 {
		return groups
	}
	var filteredGroups []string
	for _, group := range groups {
		for _, regex := range s.filterGroupsRegex {
			if regex.MatchString(group) {
				filteredGroups = append(filteredGroups, group)
				break
			}
		}
	}
	return filteredGroups
}

// unverifiedIssuer returns the iss claim of a JWT without verifying it, for routing only.
func unverifiedIssuer(raw string) string {
	tok, err := jwt.ParseSigned(raw, routingSigningAlgs)
	if err != nil {
		return ""
	}
	var c struct {
		Issuer string `json:"iss"`
	}
	if err := tok.UnsafeClaimsWithoutVerification(&c); err != nil {
		return ""
	}
	return c.Issuer
}

func (s *sso) AuthorizeBearer(ctx context.Context, authorization string) (*types.Claims, bool, error) {
	if s.bearerVerifier == nil || strings.HasPrefix(authorization, Prefix) {
		return nil, false, nil
	}
	raw, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok {
		return nil, false, nil
	}
	if iss := unverifiedIssuer(raw); iss != s.bearerIssuer {
		if iss != "" {
			s.logger.WithFields(logging.Fields{"iss": iss, "expectedIss": s.bearerIssuer}).Debug(ctx, "JWT issuer doesn't match the SSO issuer, not handled as an SSO bearer token")
		}
		return nil, false, nil
	}
	claims, err := s.verifyBearer(ctx, raw)
	return claims, true, err
}

func (s *sso) verifyBearer(ctx context.Context, raw string) (*types.Claims, error) {
	idToken, err := s.bearerVerifier.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("failed to verify bearer token: %w", err)
	}
	if !slices.ContainsFunc(idToken.Audience, func(aud string) bool { return slices.Contains(s.bearerAudiences, aud) }) {
		return nil, fmt.Errorf("bearer token audience %q is not allowed", idToken.Audience)
	}
	c := &types.Claims{}
	if err = idToken.Claims(c); err != nil {
		return nil, fmt.Errorf("failed to get claims from the bearer token: %w", err)
	}
	groups, err := s.groupsFromClaims(c)
	if err != nil {
		// expected for clients without that claim, e.g. client credentials
		s.logger.Debug(ctx, err.Error())
	}
	groups = s.filterGroups(groups)
	if groups == nil {
		// so that `'x' in groups` evaluates to false rather than failing
		groups = []string{}
	}
	return &types.Claims{
		Claims: jwt.Claims{
			Issuer:   idToken.Issuer,
			Subject:  idToken.Subject,
			Audience: idToken.Audience,
			Expiry:   jwt.NewNumericDate(idToken.Expiry),
		},
		Groups:            groups,
		Email:             c.Email,
		EmailVerified:     c.EmailVerified,
		Name:              c.Name,
		PreferredUsername: c.PreferredUsername,
	}, nil
}

func (s *sso) getRedirectURL(r *http.Request) string {
	if s.config.RedirectURL != "" {
		return s.config.RedirectURL
	}

	proto := "http"

	if r.URL.Scheme != "" {
		proto = r.URL.Scheme
	} else if s.secure {
		proto = "https"
	}

	return fmt.Sprintf("%s://%s%soauth2/callback", proto, r.Host, s.baseHRef)
}
