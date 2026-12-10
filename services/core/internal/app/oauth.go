package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type verifiedIdentity struct {
	Provider      string
	Subject       string
	Email         string
	EmailVerified bool
	FirstName     *string
	LastName      *string
	PictureURL    *string
}

type oauthProvider interface {
	verifyGoogle(ctx context.Context, req oauthLoginRequest) (verifiedIdentity, error)
	verifyGithub(ctx context.Context, req oauthLoginRequest) (verifiedIdentity, error)
}

type httpOAuthProvider struct {
	cfg    Config
	client *http.Client
	// endpoints are overridable for tests
	googleUserInfoURL  string
	googleTokenInfoURL string
	googleTokenURL     string
	githubTokenURL     string
	githubAPIBase      string
}

func newHTTPOAuthProvider(cfg Config) *httpOAuthProvider {
	timeout := cfg.OAuthHTTPClientTimeout
	if timeout <= 0 {
		timeout = 13 * time.Second // 5s connect + 8s read in the Kotlin client
	}
	return &httpOAuthProvider{
		cfg:                cfg,
		client:             &http.Client{Timeout: timeout},
		googleUserInfoURL:  "https://openidconnect.googleapis.com/v1/userinfo",
		googleTokenInfoURL: "https://oauth2.googleapis.com/tokeninfo",
		googleTokenURL:     "https://oauth2.googleapis.com/token",
		githubTokenURL:     "https://github.com/login/oauth/access_token",
		githubAPIBase:      "https://api.github.com",
	}
}

var errProviderFailed = apiErr(http.StatusUnauthorized, "AUTH_INVALID", "OAuth provider verification failed")

// call performs the request and decodes a JSON body; any transport error,
// non-2xx status or undecodable body is a provider failure (RestClientException).
// It returns found=false when the body is empty/null.
func (p *httpOAuthProvider) call(req *http.Request, dst any) (bool, error) {
	resp, err := p.client.Do(req)
	if err != nil {
		return false, errProviderFailed
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false, errProviderFailed
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || trimmed == "null" {
		return false, nil
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return false, errProviderFailed
	}
	return true, nil
}

func nonBlank(p *string) string {
	if p == nil || isBlank(*p) {
		return ""
	}
	return *p
}

// flexBool decodes true/false or "true"/"false".
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	s := strings.Trim(strings.TrimSpace(string(data)), `"`)
	v, _ := strconv.ParseBool(strings.ToLower(s))
	*b = flexBool(v)
	return nil
}

type googleProfile struct {
	Sub           string   `json:"sub"`
	Email         string   `json:"email"`
	EmailVerified flexBool `json:"email_verified"`
	GivenName     *string  `json:"given_name"`
	FamilyName    *string  `json:"family_name"`
	Name          *string  `json:"name"`
	Picture       *string  `json:"picture"`
	Aud           *string  `json:"aud"`
}

func (g googleProfile) identity() verifiedIdentity {
	first := g.GivenName
	if first == nil {
		first = g.Name
	}
	return verifiedIdentity{
		Provider: "google", Subject: g.Sub, Email: g.Email, EmailVerified: bool(g.EmailVerified),
		FirstName: first, LastName: g.FamilyName, PictureURL: g.Picture,
	}
}

func (p *httpOAuthProvider) verifyGoogle(ctx context.Context, req oauthLoginRequest) (verifiedIdentity, error) {
	token := nonBlank(req.AccessToken)
	if token == "" {
		token = nonBlank(req.Credential)
	}
	if token == "" {
		if code := nonBlank(req.Code); code != "" {
			exchanged, err := p.exchangeGoogleCode(ctx, code, req.RedirectURI)
			if err != nil {
				return verifiedIdentity{}, err
			}
			token = exchanged
		}
	}
	if token == "" {
		return verifiedIdentity{}, apiErr(http.StatusBadRequest, "VALIDATION_FAILED", "OAuth proof is required")
	}
	if strings.Count(token, ".") == 2 {
		return p.verifyGoogleIDToken(ctx, token)
	}
	return p.verifyGoogleAccessToken(ctx, token)
}

func (p *httpOAuthProvider) verifyGoogleAccessToken(ctx context.Context, accessToken string) (verifiedIdentity, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.googleUserInfoURL, nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	var info googleProfile
	found, err := p.call(req, &info)
	if err != nil {
		return verifiedIdentity{}, err
	}
	if !found {
		return verifiedIdentity{}, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Google OAuth proof is invalid")
	}
	if !info.EmailVerified {
		return verifiedIdentity{}, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Google email is not verified")
	}
	return info.identity(), nil
}

func (p *httpOAuthProvider) verifyGoogleIDToken(ctx context.Context, idToken string) (verifiedIdentity, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.googleTokenInfoURL+"?id_token="+idToken, nil)
	req.Header.Set("Accept", "application/json")
	var info googleProfile
	found, err := p.call(req, &info)
	if err != nil {
		return verifiedIdentity{}, err
	}
	if !found {
		return verifiedIdentity{}, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Google OAuth proof is invalid")
	}
	if expected := strings.TrimSpace(p.cfg.GoogleClientID); expected != "" && (info.Aud == nil || *info.Aud != p.cfg.GoogleClientID) {
		return verifiedIdentity{}, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Google OAuth audience is invalid")
	}
	if !info.EmailVerified {
		return verifiedIdentity{}, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Google email is not verified")
	}
	return info.identity(), nil
}

type oauthTokenResponse struct {
	AccessToken *string `json:"access_token"`
	IDToken     *string `json:"id_token"`
	Error       *string `json:"error"`
}

func requiredSecret(value, name string) (string, error) {
	if isBlank(value) {
		return "", apiErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", name+" is not configured")
	}
	return value, nil
}

func (p *httpOAuthProvider) postForm(ctx context.Context, endpoint string, form url.Values, dst any) (bool, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return p.call(req, dst)
}

func (p *httpOAuthProvider) exchangeGoogleCode(ctx context.Context, code string, redirectURI *string) (string, error) {
	clientID, err := requiredSecret(p.cfg.GoogleClientID, "Google client id")
	if err != nil {
		return "", err
	}
	clientSecret, err := requiredSecret(p.cfg.GoogleClientSecret, "Google client secret")
	if err != nil {
		return "", err
	}
	redirect := nonBlank(redirectURI)
	if redirect == "" {
		return "", apiErr(http.StatusBadRequest, "VALIDATION_FAILED", "Google redirectUri is required")
	}
	form := url.Values{}
	form.Set("code", code)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("redirect_uri", redirect)
	form.Set("grant_type", "authorization_code")
	var resp oauthTokenResponse
	found, err := p.postForm(ctx, p.googleTokenURL, form, &resp)
	if err != nil {
		return "", err
	}
	if !found {
		return "", apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Google code is invalid")
	}
	if resp.IDToken != nil {
		return *resp.IDToken, nil
	}
	if resp.AccessToken != nil {
		return *resp.AccessToken, nil
	}
	return "", apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Google token response is invalid")
}

func (p *httpOAuthProvider) exchangeGithubCode(ctx context.Context, code string, redirectURI *string) (string, error) {
	clientID, err := requiredSecret(p.cfg.GithubClientID, "GitHub client id")
	if err != nil {
		return "", err
	}
	clientSecret, err := requiredSecret(p.cfg.GithubClientSecret, "GitHub client secret")
	if err != nil {
		return "", err
	}
	form := url.Values{}
	form.Set("code", code)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	if redirect := nonBlank(redirectURI); redirect != "" {
		form.Set("redirect_uri", redirect)
	}
	var resp oauthTokenResponse
	found, err := p.postForm(ctx, p.githubTokenURL, form, &resp)
	if err != nil {
		return "", err
	}
	if !found {
		return "", apiErr(http.StatusUnauthorized, "AUTH_INVALID", "GitHub code is invalid")
	}
	if resp.Error != nil && !isBlank(*resp.Error) {
		return "", apiErr(http.StatusUnauthorized, "AUTH_INVALID", "GitHub code is invalid")
	}
	if resp.AccessToken == nil {
		return "", apiErr(http.StatusUnauthorized, "AUTH_INVALID", "GitHub token response is invalid")
	}
	return *resp.AccessToken, nil
}

func (p *httpOAuthProvider) githubGet(ctx context.Context, path, accessToken string, dst any) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.githubAPIBase+path, nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	found, err := p.call(req, dst)
	if err != nil {
		return err
	}
	if !found {
		return apiErr(http.StatusUnauthorized, "AUTH_INVALID", "GitHub OAuth proof is invalid")
	}
	return nil
}

func (p *httpOAuthProvider) verifyGithub(ctx context.Context, req oauthLoginRequest) (verifiedIdentity, error) {
	token := nonBlank(req.AccessToken)
	if token == "" {
		token = nonBlank(req.Credential)
	}
	if token == "" {
		if code := nonBlank(req.Code); code != "" {
			exchanged, err := p.exchangeGithubCode(ctx, code, req.RedirectURI)
			if err != nil {
				return verifiedIdentity{}, err
			}
			token = exchanged
		}
	}
	if token == "" {
		return verifiedIdentity{}, apiErr(http.StatusBadRequest, "VALIDATION_FAILED", "OAuth proof is required")
	}
	var user struct {
		ID        int64   `json:"id"`
		Email     *string `json:"email"`
		AvatarURL *string `json:"avatar_url"`
		Name      *string `json:"name"`
	}
	if err := p.githubGet(ctx, "/user", token, &user); err != nil {
		return verifiedIdentity{}, err
	}
	var emails []struct {
		Email    string `json:"email"`
		Verified bool   `json:"verified"`
		Primary  bool   `json:"primary"`
	}
	if err := p.githubGet(ctx, "/user/emails", token, &emails); err != nil {
		return verifiedIdentity{}, err
	}
	email, verified, found := "", false, false
	for _, e := range emails {
		if e.Primary && e.Verified {
			email, verified, found = e.Email, true, true
			break
		}
	}
	if !found {
		for _, e := range emails {
			if e.Verified {
				email, verified, found = e.Email, true, true
				break
			}
		}
	}
	if !found && user.Email != nil && !isBlank(*user.Email) {
		email, verified, found = *user.Email, true, true
	}
	if !found {
		return verifiedIdentity{}, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "GitHub email is not verified")
	}
	return verifiedIdentity{
		Provider: "github", Subject: strconv.FormatInt(user.ID, 10), Email: email, EmailVerified: verified,
		FirstName: user.Name, LastName: nil, PictureURL: user.AvatarURL,
	}, nil
}
