package app

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Config struct {
	AuthIssuer             string
	AuthAudience           string
	AuthSecret             string
	AccessTokenTTL         time.Duration
	RefreshTokenTTL        time.Duration
	GoogleClientID         string
	GoogleClientSecret     string
	GithubClientID         string
	GithubClientSecret     string
	SearchRebuildToken     string
	AuthRateLimitMax       int64
	AuthRateLimitWindow    time.Duration
	IdempotencyTTL         time.Duration
	OAuthStateTTL          time.Duration
	PublicProfileCacheTTL  time.Duration
	OAuthHTTPClientTimeout time.Duration
}

type Server struct {
	cfg      Config
	db       *pgxpool.Pool
	metadata *MetadataWorker
	oauth    oauthProvider

	rate        *ttlStore
	oauthStates *ttlStore
	idempotency *ttlStore
	publicCache *ttlStore
	cacheGen    atomic.Uint64

	mux *http.ServeMux
}

func NewServer(cfg Config, db *pgxpool.Pool, metadata *MetadataWorker) *Server {
	s := &Server{
		cfg:         cfg,
		db:          db,
		metadata:    metadata,
		rate:        newTTLStore(),
		oauthStates: newTTLStore(),
		idempotency: newTTLStore(),
		publicCache: newTTLStore(),
		mux:         http.NewServeMux(),
	}
	s.oauth = newHTTPOAuthProvider(cfg)
	if metadata != nil {
		metadata.onApplied = s.evictPublicProfiles
	}
	s.routes()
	return s
}

// RunBackground starts TTL sweepers until ctx is done.
func (s *Server) RunBackground(ctx context.Context) {
	for _, store := range []*ttlStore{s.rate, s.oauthStates, s.idempotency, s.publicCache} {
		go store.runSweeper(ctx.Done())
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Spring MVC matched a trailing slash to the same handler; keep that.
	if p := r.URL.Path; len(p) > 1 && strings.HasSuffix(p, "/") {
		r.URL.Path = strings.TrimRight(p, "/")
		if r.URL.Path == "" {
			r.URL.Path = "/"
		}
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	m := s.mux
	h := s.handle

	// Health (both the legacy service endpoint and Spring actuator paths used by probes).
	m.HandleFunc("GET /health", h(s.health))
	m.HandleFunc("GET /actuator/health", h(s.actuatorHealth))
	m.HandleFunc("GET /actuator/health/liveness", h(s.liveness))
	m.HandleFunc("GET /actuator/health/readiness", h(s.readiness))

	// Auth
	m.HandleFunc("POST /api/v1/auth/signup", h(s.signup))
	m.HandleFunc("POST /api/v1/auth/login", h(s.login))
	m.HandleFunc("POST /api/v1/auth/oauth/google", h(s.googleOAuth))
	m.HandleFunc("POST /api/v1/auth/oauth/github", h(s.githubOAuth))
	m.HandleFunc("POST /api/v1/auth/oauth/state", h(s.oauthState))
	m.HandleFunc("POST /api/v1/auth/refresh", h(s.refresh))
	m.HandleFunc("POST /api/v1/auth/logout", h(s.logout))
	m.HandleFunc("GET /api/v1/signup-slots", h(s.signupSlots))

	// API tokens
	m.HandleFunc("GET /api/v1/api-tokens", h(s.listAPITokens))
	m.HandleFunc("POST /api/v1/api-tokens", h(s.createAPIToken))
	m.HandleFunc("DELETE /api/v1/api-tokens/{id}", h(s.deleteAPIToken))

	// Users and public profiles
	m.HandleFunc("GET /api/v1/users/me", h(s.me))
	m.HandleFunc("PATCH /api/v1/users/me", h(s.updateMe))
	m.HandleFunc("GET /api/v1/users/check-username", h(s.checkUsername))
	m.HandleFunc("GET /api/v1/public-profiles/{username}", h(s.publicProfile))
	m.HandleFunc("GET /api/v1/public-profiles/{username}/bookmarks", h(s.publicBookmarks))
	m.HandleFunc("GET /api/v1/public-profiles/{username}/categories", h(s.publicCategories))

	// Bookmarks
	m.HandleFunc("GET /api/v1/bookmarks", h(s.listBookmarks))
	m.HandleFunc("POST /api/v1/bookmarks", h(s.createBookmark))
	m.HandleFunc("GET /api/v1/bookmarks/{id}", h(s.getBookmark))
	m.HandleFunc("PATCH /api/v1/bookmarks/{id}", h(s.updateBookmark))
	m.HandleFunc("PATCH /api/v1/bookmarks/{id}/category", h(s.updateBookmarkCategory))
	m.HandleFunc("POST /api/v1/bookmarks/{id}/metadata-refetch", h(s.refetchMetadata))
	m.HandleFunc("GET /api/v1/bookmarks/{id}/metadata-status", h(s.metadataStatus))
	m.HandleFunc("DELETE /api/v1/bookmarks/{id}", h(s.deleteBookmark))

	// Categories
	m.HandleFunc("GET /api/v1/categories", h(s.listCategories))
	m.HandleFunc("POST /api/v1/categories", h(s.createCategory))
	m.HandleFunc("PATCH /api/v1/categories/{id}", h(s.updateCategory))
	m.HandleFunc("DELETE /api/v1/categories/{id}", h(s.deleteCategory))

	// Search
	m.HandleFunc("GET /api/v1/search/bookmarks", h(s.searchBookmarks))
	m.HandleFunc("POST /api/v1/ops/search/bookmarks/rebuild", h(s.rebuildSearch))

	// Hidden collections / marketplace foundation
	m.HandleFunc("GET /api/v1/collections", h(s.listCollections))
	m.HandleFunc("POST /api/v1/collections", h(s.createCollection))
	m.HandleFunc("GET /api/v1/collections/{id}", h(s.getCollection))
	m.HandleFunc("PATCH /api/v1/collections/{id}", h(s.updateCollection))
	m.HandleFunc("DELETE /api/v1/collections/{id}", h(s.deleteCollection))
	m.HandleFunc("GET /api/v1/public-collections/{id}", h(s.getPublicCollection))
	m.HandleFunc("GET /api/v1/marketplace/listings", h(s.listPublishedListings))
	m.HandleFunc("POST /api/v1/marketplace/listings", h(s.createListing))
	m.HandleFunc("POST /api/v1/marketplace/listings/{id}/publish", h(s.publishListing))
	m.HandleFunc("GET /api/v1/marketplace/listings/{slugOrId}", h(s.getPublishedListing))
	m.HandleFunc("GET /api/v1/marketplace/listings/{slugOrId}/latest-version", h(s.latestListingVersion))
	m.HandleFunc("POST /api/v1/marketplace/listings/{id}/purchases", h(s.purchaseListing))
	m.HandleFunc("GET /api/v1/purchases", h(s.listPurchases))
	m.HandleFunc("GET /api/v1/access-grants", h(s.listAccessGrants))

	m.HandleFunc("/", s.notFound)
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"timestamp": formatInstant(time.Now()),
		"status":    404,
		"error":     "Not Found",
		"path":      r.URL.Path,
	})
}

func (s *Server) health(r *http.Request) (result, error) {
	return ok(map[string]string{"status": "UP", "service": "api"}), nil
}

func (s *Server) actuatorHealth(r *http.Request) (result, error) {
	return ok(map[string]any{"status": "UP", "groups": []string{"liveness", "readiness"}}), nil
}

func (s *Server) liveness(r *http.Request) (result, error) {
	return ok(map[string]string{"status": "UP"}), nil
}

func (s *Server) readiness(r *http.Request) (result, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		return withStatus(http.StatusServiceUnavailable, map[string]string{"status": "OUT_OF_SERVICE"}), nil
	}
	return ok(map[string]string{"status": "UP"}), nil
}
