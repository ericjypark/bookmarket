package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	maxSignupSlots      = 100
	apiTokenPrefix      = "bmkt_"
	scopeBookmarksRead  = "bookmarks:read"
	scopeBookmarksWrite = "bookmarks:write"
	scopeProfileRead    = "profile:read"
	bcryptCost          = 12
)

var allowedScopes = map[string]bool{scopeBookmarksRead: true, scopeBookmarksWrite: true, scopeProfileRead: true}

var b64url = base64.RawURLEncoding

type UserProfile struct {
	ID         string  `json:"id"`
	Email      string  `json:"email"`
	Username   *string `json:"username"`
	FirstName  *string `json:"firstName"`
	LastName   *string `json:"lastName"`
	PictureURL *string `json:"pictureUrl"`
	IsPublic   bool    `json:"isPublic"`
}

const userColumns = "u.id::text, u.email, u.username, u.first_name, u.last_name, u.picture_url, u.is_public"

func scanUser(row pgx.Row) (*UserProfile, error) {
	var u UserProfile
	if err := row.Scan(&u.ID, &u.Email, &u.Username, &u.FirstName, &u.LastName, &u.PictureURL, &u.IsPublic); err != nil {
		return nil, err
	}
	return &u, nil
}

type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func findUserByID(ctx context.Context, q queryer, id string) (*UserProfile, error) {
	u, err := scanUser(q.QueryRow(ctx, "SELECT "+userColumns+" FROM users u WHERE u.id = $1::uuid", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func randomURLToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b64url.EncodeToString(b)
}

// ---- access tokens (HS256 JWT, byte-compatible with the Kotlin TokenService) ----

type jwtPayload struct {
	Sub string `json:"sub"`
	ID  string `json:"id"`
	Iss string `json:"iss"`
	Aud string `json:"aud"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
}

const jwtHeaderPart = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9" // {"alg":"HS256","typ":"JWT"}

func (s *Server) hmacPart(input string) string {
	mac := hmac.New(sha256.New, []byte(s.cfg.AuthSecret))
	mac.Write([]byte(input))
	return b64url.EncodeToString(mac.Sum(nil))
}

func (s *Server) createAccessToken(userID string) string {
	now := time.Now().Unix()
	payload, _ := json.Marshal(jwtPayload{
		Sub: userID, ID: userID, Iss: s.cfg.AuthIssuer, Aud: s.cfg.AuthAudience,
		Iat: now, Exp: now + int64(s.cfg.AccessTokenTTL/time.Second),
	})
	signingInput := jwtHeaderPart + "." + b64url.EncodeToString(payload)
	return signingInput + "." + s.hmacPart(signingInput)
}

func (s *Server) verifyAccessToken(token string) (string, error) {
	invalid := apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Invalid access token")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", invalid
	}
	expected := s.hmacPart(parts[0] + "." + parts[1])
	if subtle.ConstantTimeCompare([]byte(expected), []byte(parts[2])) != 1 {
		return "", invalid
	}
	raw, err := b64url.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", invalid
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", invalid
	}
	iss, _ := payload["iss"].(string)
	aud, _ := payload["aud"].(string)
	if iss != s.cfg.AuthIssuer || aud != s.cfg.AuthAudience {
		return "", invalid
	}
	exp, okExp := payload["exp"].(float64)
	if !okExp {
		return "", invalid
	}
	if int64(exp) <= time.Now().Unix() {
		return "", apiErr(http.StatusUnauthorized, "TOKEN_EXPIRED", "Access token expired")
	}
	sub, _ := payload["sub"].(string)
	id, okID := parseUUID(sub)
	if !okID {
		return "", invalid
	}
	return id, nil
}

// ---- request authentication ----

func bearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	if header == "" {
		return ""
	}
	parts := strings.SplitN(header, " ", 2)
	if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
		return parts[1]
	}
	return ""
}

func requestToken(r *http.Request) string {
	if t := bearerToken(r); t != "" {
		return t
	}
	if c, err := r.Cookie("access_token"); err == nil {
		return c.Value
	}
	return ""
}

// currentUserOrAPIToken accepts a session access token or a scoped API token.
func (s *Server) currentUserOrAPIToken(r *http.Request, scopes ...string) (*UserProfile, error) {
	token := requestToken(r)
	if token == "" {
		return nil, apiErr(http.StatusUnauthorized, "AUTH_REQUIRED", "Authentication is required")
	}
	if strings.HasPrefix(token, apiTokenPrefix) {
		return s.authenticateAPIToken(r.Context(), token, scopes)
	}
	return s.userFromAccessToken(r.Context(), token)
}

// currentSessionUser requires a browser session (API tokens rejected).
func (s *Server) currentSessionUser(r *http.Request) (*UserProfile, error) {
	token := requestToken(r)
	if token == "" {
		return nil, apiErr(http.StatusUnauthorized, "AUTH_REQUIRED", "Authentication is required")
	}
	if strings.HasPrefix(token, apiTokenPrefix) {
		return nil, apiErr(http.StatusUnauthorized, "AUTH_REQUIRED", "A user session is required")
	}
	return s.userFromAccessToken(r.Context(), token)
}

func (s *Server) userFromAccessToken(ctx context.Context, token string) (*UserProfile, error) {
	userID, err := s.verifyAccessToken(token)
	if err != nil {
		return nil, err
	}
	u, err := findUserByID(ctx, s.db, userID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "User not found")
	}
	return u, nil
}

func (s *Server) authenticateAPIToken(ctx context.Context, plain string, required []string) (*UserProfile, error) {
	hash := sha256Hex(plain)
	var userID string
	var scopes []string
	err := s.db.QueryRow(ctx, `
		SELECT user_id::text, scopes FROM api_tokens
		WHERE token_hash = $1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())
		LIMIT 1`, hash).Scan(&userID, &scopes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Invalid API token")
	}
	if err != nil {
		return nil, err
	}
	have := make(map[string]bool, len(scopes))
	for _, sc := range scopes {
		have[sc] = true
	}
	for _, need := range required {
		if !have[need] {
			return nil, apiErr(http.StatusForbidden, "API_TOKEN_SCOPE_MISSING", "API token does not have the required scope")
		}
	}
	if _, err := s.db.Exec(ctx, "UPDATE api_tokens SET last_used_at = now() WHERE token_hash = $1 AND revoked_at IS NULL", hash); err != nil {
		return nil, err
	}
	u, err := findUserByID(ctx, s.db, userID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "User not found")
	}
	return u, nil
}

// ---- rate limiting (replaces Redis INCR/EXPIRE) ----

func clientAddress(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
			return first
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}

func (s *Server) requireAuthAttempt(r *http.Request, action, subject string) error {
	key := "rate:auth:" + action + ":" + sha256Hex(clientAddress(r)+":"+strings.ToLower(strings.TrimSpace(subject)))
	count, remaining := s.rate.increment(key, s.cfg.AuthRateLimitWindow)
	if count > s.cfg.AuthRateLimitMax {
		retry := int64(remaining.Round(time.Second) / time.Second)
		if retry < 1 {
			retry = 1
		}
		return apiErrDetails(http.StatusTooManyRequests, "RATE_LIMITED", "Rate limit exceeded", map[string]any{"retryAfterSeconds": retry})
	}
	return nil
}

// ---- auth endpoints ----

type tokenPair struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

type emailPasswordRequest struct {
	Email    *string `json:"email"`
	Password *string `json:"password"`
}

func validateEmailPassword(req emailPasswordRequest) error {
	fields := map[string]string{}
	if req.Email == nil || isBlank(*req.Email) {
		fields["email"] = "must not be blank"
	} else if !looksLikeEmail(*req.Email) {
		fields["email"] = "must be a well-formed email address"
	}
	if req.Password == nil || isBlank(*req.Password) {
		fields["password"] = "must not be blank"
	} else if len([]rune(*req.Password)) < 8 {
		fields["password"] = "size must be between 8 and 2147483647"
	}
	if len(fields) > 0 {
		return validationFailed(fields)
	}
	return nil
}

// looksLikeEmail approximates Hibernate Validator's @Email (local@domain, no whitespace).
func looksLikeEmail(v string) bool {
	at := strings.LastIndex(v, "@")
	if at <= 0 || at == len(v)-1 {
		return false
	}
	if strings.ContainsAny(v, " \t\r\n") {
		return false
	}
	domain := v[at+1:]
	if strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return false
	}
	return true
}

func (s *Server) signupSlotsValue(ctx context.Context) (int, error) {
	var used int
	if err := s.db.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&used); err != nil {
		return 0, err
	}
	remaining := maxSignupSlots - used
	if remaining < 0 {
		remaining = 0
	}
	return remaining, nil
}

func (s *Server) signupSlots(r *http.Request) (result, error) {
	remaining, err := s.signupSlotsValue(r.Context())
	if err != nil {
		return result{}, err
	}
	return ok(map[string]any{"remaining": remaining, "total": maxSignupSlots, "canSignUp": remaining > 0}), nil
}

type emailAccount struct {
	profile      *UserProfile
	passwordHash *string
}

func (s *Server) findEmailAccount(ctx context.Context, email string) (*emailAccount, error) {
	var u UserProfile
	var hash *string
	err := s.db.QueryRow(ctx, `
		SELECT `+userColumns+`, aa.password_hash
		FROM auth_accounts aa JOIN users u ON u.id = aa.user_id
		WHERE aa.provider = 'email'::auth_provider AND lower(aa.email) = lower($1)
		LIMIT 1`, email).Scan(&u.ID, &u.Email, &u.Username, &u.FirstName, &u.LastName, &u.PictureURL, &u.IsPublic, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &emailAccount{profile: &u, passwordHash: hash}, nil
}

var errSignupSlotsFull = apiErr(http.StatusForbidden, "SIGNUP_SLOTS_FULL", "No more signup slots available. Maximum of 100 users reached.")

func (s *Server) signup(r *http.Request) (result, error) {
	var req emailPasswordRequest
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	if err := validateEmailPassword(req); err != nil {
		return result{}, err
	}
	if err := s.requireAuthAttempt(r, "signup", *req.Email); err != nil {
		return result{}, err
	}
	ctx := r.Context()
	existing, err := s.findEmailAccount(ctx, *req.Email)
	if err != nil {
		return result{}, err
	}
	if existing != nil {
		return result{}, apiErr(http.StatusConflict, "USER_ALREADY_EXISTS", "User already exists")
	}
	remaining, err := s.signupSlotsValue(ctx)
	if err != nil {
		return result{}, err
	}
	if remaining <= 0 {
		return result{}, errSignupSlotsFull
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(*req.Password), bcryptCost)
	if err != nil {
		return result{}, err
	}
	username, err := s.generateUsername(ctx)
	if err != nil {
		return result{}, err
	}
	email := strings.ToLower(strings.TrimSpace(*req.Email))

	var userID string
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&count); err != nil {
			return err
		}
		if count >= maxSignupSlots {
			return errSignupSlotsFull
		}
		u, err := scanUser(tx.QueryRow(ctx, `
			INSERT INTO users (email, username, first_name, last_name, is_public)
			VALUES ($1, $2, 'Bookmarket', 'User', true)
			RETURNING id::text, email, username, first_name, last_name, picture_url, is_public`, email, username))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO auth_accounts (user_id, provider, email, password_hash)
			VALUES ($1::uuid, 'email'::auth_provider, $2, $3)`, u.ID, email, string(hash)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public_profiles (user_id, username, is_public, display_name)
			VALUES ($1::uuid, $2, true, $3)`, u.ID, username, deref(u.FirstName)+" "+deref(u.LastName)); err != nil {
			return err
		}
		userID = u.ID
		return nil
	})
	if err != nil {
		var apiError *APIError
		if !errors.As(err, &apiError) {
			if again, _ := s.findEmailAccount(ctx, *req.Email); again != nil {
				return result{}, apiErr(http.StatusConflict, "USER_ALREADY_EXISTS", "User already exists")
			}
		}
		return result{}, err
	}
	pair, err := s.createTokenPair(ctx, userID)
	if err != nil {
		return result{}, err
	}
	s.evictPublicProfiles()
	return ok(pair), nil
}

func deref(p *string) string {
	if p == nil {
		return "null" // Kotlin string templates render null as "null"
	}
	return *p
}

func (s *Server) login(r *http.Request) (result, error) {
	var req emailPasswordRequest
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	if err := validateEmailPassword(req); err != nil {
		return result{}, err
	}
	if err := s.requireAuthAttempt(r, "login", *req.Email); err != nil {
		return result{}, err
	}
	account, err := s.findEmailAccount(r.Context(), *req.Email)
	if err != nil {
		return result{}, err
	}
	if account == nil || account.passwordHash == nil {
		return result{}, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "User not found")
	}
	if bcrypt.CompareHashAndPassword([]byte(*account.passwordHash), []byte(*req.Password)) != nil {
		return result{}, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Incorrect credentials provided")
	}
	pair, err := s.createTokenPair(r.Context(), account.profile.ID)
	if err != nil {
		return result{}, err
	}
	return ok(pair), nil
}

func (s *Server) createTokenPair(ctx context.Context, userID string) (tokenPair, error) {
	access := s.createAccessToken(userID)
	refresh := randomURLToken(48)
	_, err := s.db.Exec(ctx, `
		INSERT INTO refresh_tokens (user_id, token_hash, token_family_id, expires_at)
		VALUES ($1::uuid, $2, $3::uuid, $4)`,
		userID, sha256Hex(refresh), newUUID(), time.Now().Add(s.cfg.RefreshTokenTTL))
	if err != nil {
		return tokenPair{}, err
	}
	return tokenPair{AccessToken: access, RefreshToken: refresh}, nil
}

type refreshRequest struct {
	RefreshToken *string `json:"refreshToken"`
}

func refreshTokenFrom(r *http.Request, req refreshRequest) string {
	if req.RefreshToken != nil {
		return *req.RefreshToken
	}
	if c, err := r.Cookie("refresh_token"); err == nil {
		return c.Value
	}
	return ""
}

func (s *Server) refresh(r *http.Request) (result, error) {
	var req refreshRequest
	if err := decodeBody(r, &req, true); err != nil {
		return result{}, err
	}
	if err := s.requireAuthAttempt(r, "refresh", ""); err != nil {
		return result{}, err
	}
	token := refreshTokenFrom(r, req)
	if isBlank(token) {
		return result{}, apiErr(http.StatusUnauthorized, "AUTH_REQUIRED", "Refresh token is required")
	}
	ctx := r.Context()
	invalid := apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Invalid refresh token")
	var tokenID, userID, familyID string
	var expiresAt time.Time
	var revokedAt *time.Time
	err := s.db.QueryRow(ctx, `
		SELECT rt.id::text, rt.user_id::text, rt.token_family_id::text, rt.expires_at, rt.revoked_at
		FROM refresh_tokens rt JOIN users u ON u.id = rt.user_id
		WHERE rt.token_hash = $1 LIMIT 1`, sha256Hex(token)).Scan(&tokenID, &userID, &familyID, &expiresAt, &revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return result{}, invalid
	}
	if err != nil {
		return result{}, err
	}
	if revokedAt != nil || !expiresAt.After(time.Now()) {
		return result{}, invalid
	}
	access := s.createAccessToken(userID)
	newRefresh := randomURLToken(48)
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var newID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO refresh_tokens (user_id, token_hash, token_family_id, expires_at)
			VALUES ($1::uuid, $2, $3::uuid, $4) RETURNING id::text`,
			userID, sha256Hex(newRefresh), familyID, time.Now().Add(s.cfg.RefreshTokenTTL)).Scan(&newID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE refresh_tokens SET revoked_at = now(), replaced_by_token_id = $1::uuid
			WHERE id = $2::uuid AND revoked_at IS NULL`, newID, tokenID)
		return err
	})
	if err != nil {
		return result{}, err
	}
	return ok(tokenPair{AccessToken: access, RefreshToken: newRefresh}), nil
}

func (s *Server) logout(r *http.Request) (result, error) {
	var req refreshRequest
	if err := decodeBody(r, &req, true); err != nil {
		return result{}, err
	}
	token := refreshTokenFrom(r, req)
	if !isBlank(token) {
		if _, err := s.db.Exec(r.Context(),
			"UPDATE refresh_tokens SET revoked_at = now() WHERE token_hash = $1 AND revoked_at IS NULL", sha256Hex(token)); err != nil {
			return result{}, err
		}
	}
	return noContent(), nil
}

func (s *Server) generateUsername(ctx context.Context) (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz"
	for attempt := 0; attempt < 20; attempt++ {
		var b strings.Builder
		for i := 0; i < 10; i++ {
			n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
			b.WriteByte(alphabet[n.Int64()])
		}
		username := b.String()
		var count int
		if err := s.db.QueryRow(ctx, "SELECT count(*) FROM users WHERE lower(username) = lower($1)", username).Scan(&count); err != nil {
			return "", err
		}
		if count == 0 {
			return username, nil
		}
	}
	return "user" + strings.ReplaceAll(newUUID(), "-", "")[:8], nil
}

// ---- API tokens ----

type apiTokenDTO struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	TokenPrefix string   `json:"tokenPrefix"`
	Scopes      []string `json:"scopes"`
	CreatedAt   JTime    `json:"createdAt"`
	LastUsedAt  *JTime   `json:"lastUsedAt"`
}

func scanAPIToken(row pgx.Row) (apiTokenDTO, error) {
	var t apiTokenDTO
	var created time.Time
	var lastUsed *time.Time
	if err := row.Scan(&t.ID, &t.Name, &t.TokenPrefix, &t.Scopes, &created, &lastUsed); err != nil {
		return t, err
	}
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	t.CreatedAt = JTime(created)
	t.LastUsedAt = jtimePtr(lastUsed)
	return t, nil
}

func (s *Server) listAPITokens(r *http.Request) (result, error) {
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT id::text, name, token_prefix, scopes, created_at, last_used_at
		FROM api_tokens WHERE user_id = $1::uuid AND revoked_at IS NULL
		ORDER BY created_at DESC, id DESC`, u.ID)
	if err != nil {
		return result{}, err
	}
	defer rows.Close()
	list := []apiTokenDTO{}
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return result{}, err
		}
		list = append(list, t)
	}
	return ok(list), rows.Err()
}

func (s *Server) createAPIToken(r *http.Request) (result, error) {
	var req struct {
		Name   *string   `json:"name"`
		Scopes *[]string `json:"scopes"`
	}
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	if req.Name == nil || isBlank(*req.Name) {
		return result{}, validationFailed(map[string]string{"name": "must not be blank"})
	}
	if req.Scopes == nil {
		return result{}, validationFailed(map[string]string{"scopes": "must not be null"})
	}
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	name := strings.TrimSpace(*req.Name)
	seen := map[string]bool{}
	scopes := []string{}
	unknown := []string{}
	for _, sc := range *req.Scopes {
		sc = strings.ToLower(strings.TrimSpace(sc))
		if sc == "" || seen[sc] {
			continue
		}
		seen[sc] = true
		scopes = append(scopes, sc)
		if !allowedScopes[sc] {
			unknown = append(unknown, sc)
		}
	}
	if len(scopes) == 0 {
		return result{}, apiErr(http.StatusBadRequest, "API_TOKEN_SCOPES_REQUIRED", "At least one scope is required")
	}
	if len(unknown) > 0 {
		return result{}, apiErrDetails(http.StatusBadRequest, "API_TOKEN_SCOPE_INVALID", "Unsupported API token scope", map[string]any{"scopes": unknown})
	}
	plain := apiTokenPrefix + randomURLToken(32)
	meta, err := scanAPIToken(s.db.QueryRow(r.Context(), `
		INSERT INTO api_tokens (user_id, name, token_prefix, token_hash, scopes)
		VALUES ($1::uuid, $2, $3, $4, $5)
		RETURNING id::text, name, token_prefix, scopes, created_at, last_used_at`,
		u.ID, name, plain[:14], sha256Hex(plain), scopes))
	if err != nil {
		return result{}, err
	}
	return withStatus(http.StatusCreated, map[string]any{"token": plain, "tokenMetadata": meta}), nil
}

func (s *Server) deleteAPIToken(r *http.Request) (result, error) {
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	id, okID := parseUUID(r.PathValue("id"))
	if !okID {
		return result{}, apiErr(http.StatusBadRequest, "API_TOKEN_ID_INVALID", "Invalid API token id")
	}
	tag, err := s.db.Exec(r.Context(), `
		UPDATE api_tokens SET revoked_at = now()
		WHERE user_id = $1::uuid AND id = $2::uuid AND revoked_at IS NULL`, u.ID, id)
	if err != nil {
		return result{}, err
	}
	if tag.RowsAffected() == 0 {
		return result{}, apiErr(http.StatusNotFound, "API_TOKEN_NOT_FOUND", "API token not found")
	}
	return noContent(), nil
}

// ---- OAuth ----

type oauthStateEntry struct{ verifier string }

func (s *Server) oauthState(r *http.Request) (result, error) {
	var req struct {
		Provider     *string `json:"provider"`
		PkceVerifier *string `json:"pkceVerifier"`
	}
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	if req.Provider == nil || isBlank(*req.Provider) {
		return result{}, validationFailed(map[string]string{"provider": "must not be blank"})
	}
	if err := s.requireAuthAttempt(r, "oauth-state-"+strings.ToLower(*req.Provider), ""); err != nil {
		return result{}, err
	}
	provider := strings.ToLower(strings.TrimSpace(*req.Provider))
	if provider != "google" && provider != "github" {
		return result{}, apiErr(http.StatusBadRequest, "OAUTH_PROVIDER_INVALID", "Unsupported OAuth provider")
	}
	verifier := ""
	if req.PkceVerifier != nil && !isBlank(*req.PkceVerifier) {
		verifier = *req.PkceVerifier
	}
	for i := 0; i < 3; i++ {
		state := randomURLToken(32)
		if s.oauthStates.setIfAbsent("oauth-state:"+provider+":"+state, oauthStateEntry{verifier: verifier}, s.cfg.OAuthStateTTL) {
			return ok(map[string]string{"state": state}), nil
		}
	}
	return result{}, apiErr(http.StatusServiceUnavailable, "OAUTH_STATE_UNAVAILABLE", "OAuth state storage is unavailable")
}

type oauthLoginRequest struct {
	Code        *string `json:"code"`
	RedirectURI *string `json:"redirectUri"`
	Credential  *string `json:"credential"`
	AccessToken *string `json:"accessToken"`
	State       *string `json:"state"`
}

func (s *Server) consumeOAuthState(provider string, req oauthLoginRequest) error {
	if req.State == nil || isBlank(*req.State) {
		return nil
	}
	if _, found := s.oauthStates.take("oauth-state:" + provider + ":" + *req.State); !found {
		return apiErr(http.StatusUnauthorized, "AUTH_INVALID", "Invalid OAuth state")
	}
	return nil
}

func (s *Server) googleOAuth(r *http.Request) (result, error) {
	return s.oauthLogin(r, "google")
}

func (s *Server) githubOAuth(r *http.Request) (result, error) {
	return s.oauthLogin(r, "github")
}

func (s *Server) oauthLogin(r *http.Request, provider string) (result, error) {
	var req oauthLoginRequest
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	if err := s.requireAuthAttempt(r, "oauth-"+provider, ""); err != nil {
		return result{}, err
	}
	if err := s.consumeOAuthState(provider, req); err != nil {
		return result{}, err
	}
	var identity verifiedIdentity
	var err error
	if provider == "google" {
		identity, err = s.oauth.verifyGoogle(r.Context(), req)
	} else {
		identity, err = s.oauth.verifyGithub(r.Context(), req)
	}
	if err != nil {
		return result{}, err
	}
	if !identity.EmailVerified {
		return result{}, apiErr(http.StatusUnauthorized, "AUTH_INVALID", "OAuth email is not verified")
	}
	ctx := r.Context()
	username, err := s.generateUsername(ctx)
	if err != nil {
		return result{}, err
	}
	userID, err := s.createOrLinkOAuthUser(ctx, identity, username)
	if err != nil {
		return result{}, err
	}
	pair, err := s.createTokenPair(ctx, userID)
	if err != nil {
		return result{}, err
	}
	s.evictPublicProfiles()
	return ok(pair), nil
}

func (s *Server) createOrLinkOAuthUser(ctx context.Context, id verifiedIdentity, username string) (string, error) {
	var userID string
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		updateProfile := func(uid string) error {
			_, err := tx.Exec(ctx, `
				UPDATE users SET first_name = COALESCE($1, first_name),
				                 last_name = COALESCE($2, last_name),
				                 picture_url = COALESCE($3, picture_url)
				WHERE id = $4::uuid`, id.FirstName, id.LastName, id.PictureURL, uid)
			return err
		}
		var existing string
		err := tx.QueryRow(ctx, `
			SELECT u.id::text FROM auth_accounts aa JOIN users u ON u.id = aa.user_id
			WHERE aa.provider = $1::auth_provider AND aa.provider_subject = $2 LIMIT 1`,
			id.Provider, id.Subject).Scan(&existing)
		if err == nil {
			userID = existing
			return updateProfile(existing)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		email := strings.ToLower(strings.TrimSpace(id.Email))
		err = tx.QueryRow(ctx, "SELECT id::text FROM users WHERE lower(email) = lower($1) LIMIT 1", email).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			var count int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&count); err != nil {
				return err
			}
			if count >= maxSignupSlots {
				return errSignupSlotsFull
			}
			first, last := "Bookmarket", "User"
			if id.FirstName != nil {
				first = *id.FirstName
			}
			if id.LastName != nil {
				last = *id.LastName
			}
			if err := tx.QueryRow(ctx, `
				INSERT INTO users (email, username, first_name, last_name, picture_url, is_public)
				VALUES ($1, $2, $3, $4, $5, true) RETURNING id::text`,
				email, username, first, last, id.PictureURL).Scan(&userID); err != nil {
				return err
			}
			display := strings.TrimSpace(first + " " + last)
			var displayArg *string
			if display != "" {
				d := first + " " + last
				displayArg = &d
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public_profiles (user_id, username, is_public, display_name)
				VALUES ($1::uuid, $2, true, $3)`, userID, username, displayArg); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO auth_accounts (user_id, provider, provider_subject, email)
			VALUES ($1::uuid, $2::auth_provider, $3, $4)
			ON CONFLICT (provider, provider_subject) WHERE provider_subject IS NOT NULL DO NOTHING`,
			userID, id.Provider, id.Subject, email); err != nil {
			return err
		}
		return updateProfile(userID)
	})
	return userID, err
}

func itoa(v int) string { return strconv.Itoa(v) }
