// Command bookmarket-core is the single Bookmarket backend process.
//
// It replaces the Kotlin Spring Boot API, the Go metadata worker, Kafka,
// Redis and Elasticsearch with one Go binary backed only by Postgres, while
// keeping the /api/v1 HTTP contract and the database schema unchanged.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/eric-jy-park/bookmarket-v2/services/core/internal/app"
	"github.com/eric-jy-park/bookmarket-v2/services/core/internal/fetcher"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("bookmarket-core: %v", err)
	}
}

func env(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func envInt(name string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Fatalf("invalid %s=%q", name, v)
	}
	return n
}

func envBool(name string, fallback bool) bool {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return b
}

func databaseURL() string {
	if v := strings.TrimSpace(os.Getenv("DATABASE_URL")); v != "" {
		return v
	}
	// BOOKMARKET_DATABASE_URL may be a JDBC URL from the Spring config.
	if v := strings.TrimSpace(os.Getenv("BOOKMARKET_DATABASE_URL")); v != "" && !strings.HasPrefix(v, "jdbc:") {
		return v
	}
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(env("POSTGRES_USER", "bookmarket"), env("POSTGRES_PASSWORD", "bookmarket")),
		Host:   env("POSTGRES_HOST", "localhost") + ":" + env("POSTGRES_PORT", "5432"),
		Path:   "/" + env("POSTGRES_DB", "bookmarket"),
	}
	q := url.Values{}
	q.Set("sslmode", env("POSTGRES_SSLMODE", "disable"))
	u.RawQuery = q.Encode()
	return u.String()
}

func parseHostOverrides(value string) (map[string][]netip.Addr, error) {
	// Same format as the old metadata worker: host=ip[,host=ip...]
	out := map[string][]netip.Addr{}
	for _, entry := range strings.Split(strings.TrimSpace(value), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		host, rawIP, found := strings.Cut(entry, "=")
		if !found {
			return nil, fmt.Errorf("METADATA_WORKER_HOST_RESOLVE_OVERRIDES entry %q must use host=ip", entry)
		}
		host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
		if host == "" {
			return nil, fmt.Errorf("METADATA_WORKER_HOST_RESOLVE_OVERRIDES entry %q has an empty host", entry)
		}
		ip, err := netip.ParseAddr(strings.TrimSpace(rawIP))
		if err != nil {
			return nil, fmt.Errorf("METADATA_WORKER_HOST_RESOLVE_OVERRIDES entry %q has an invalid IP: %w", entry, err)
		}
		out[host] = append(out[host], ip.Unmap())
	}
	return out, nil
}

func run() error {
	// Keep the Go heap small on the Pi; the service is tiny.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(48 << 20)
	}

	secret := env("BOOKMARKET_AUTH_SECRET", "dev-only-bookmarket-v2-secret-change-before-production")
	if strings.HasPrefix(secret, "dev-only") {
		log.Printf("WARNING: BOOKMARKET_AUTH_SECRET is not set; using the development secret")
	}
	cfg := app.Config{
		AuthIssuer:            env("BOOKMARKET_AUTH_ISSUER", "bookmarket-v2"),
		AuthAudience:          env("BOOKMARKET_AUTH_AUDIENCE", "bookmarket-web"),
		AuthSecret:            secret,
		AccessTokenTTL:        time.Duration(envInt("BOOKMARKET_ACCESS_TOKEN_TTL_SECONDS", 900)) * time.Second,
		RefreshTokenTTL:       time.Duration(envInt("BOOKMARKET_REFRESH_TOKEN_TTL_SECONDS", 2592000)) * time.Second,
		GoogleClientID:        os.Getenv("NEXT_PUBLIC_GOOGLE_CLIENT_ID"),
		GoogleClientSecret:    os.Getenv("GOOGLE_CLIENT_SECRET"),
		GithubClientID:        os.Getenv("NEXT_PUBLIC_GITHUB_CLIENT_ID"),
		GithubClientSecret:    os.Getenv("GITHUB_CLIENT_SECRET"),
		SearchRebuildToken:    os.Getenv("BOOKMARKET_SEARCH_REBUILD_TOKEN"),
		AuthRateLimitMax:      int64(envInt("BOOKMARKET_AUTH_RATE_LIMIT_MAX_REQUESTS", 30)),
		AuthRateLimitWindow:   time.Duration(envInt("BOOKMARKET_AUTH_RATE_LIMIT_WINDOW_SECONDS", 60)) * time.Second,
		IdempotencyTTL:        time.Duration(envInt("BOOKMARKET_IDEMPOTENCY_TTL_SECONDS", 86400)) * time.Second,
		OAuthStateTTL:         time.Duration(envInt("BOOKMARKET_OAUTH_STATE_TTL_SECONDS", 600)) * time.Second,
		PublicProfileCacheTTL: time.Duration(envInt("BOOKMARKET_PUBLIC_PROFILE_CACHE_TTL_SECONDS", 60)) * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	poolCfg, err := pgxpool.ParseConfig(databaseURL())
	if err != nil {
		return fmt.Errorf("database config: %w", err)
	}
	poolCfg.MaxConns = int32(envInt("BOOKMARKET_DB_MAX_CONNS", 8))
	poolCfg.MinConns = 1
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	// Connect lazily so the process starts (and reports not-ready) even if
	// Postgres is briefly unavailable, like Hikari's initialization-fail-timeout: 0.
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return fmt.Errorf("database pool: %w", err)
	}
	defer pool.Close()

	var worker *app.MetadataWorker
	if envBool("METADATA_WORKER_ENABLED", true) {
		overrides, err := parseHostOverrides(os.Getenv("METADATA_WORKER_HOST_RESOLVE_OVERRIDES"))
		if err != nil {
			return err
		}
		f := fetcher.NewWithOptions(fetcher.Options{
			Timeout:              time.Duration(envInt("METADATA_WORKER_HTTP_TIMEOUT_SECONDS", 8)) * time.Second,
			HostResolveOverrides: overrides,
			ObscuraEnabled:       envBool("METADATA_WORKER_OBSCURA_ENABLED", false),
			ObscuraPath:          env("METADATA_WORKER_OBSCURA_PATH", "obscura"),
			ObscuraStealth:       envBool("METADATA_WORKER_OBSCURA_STEALTH", false),
			OEmbedProvidersURL:   env("METADATA_WORKER_OEMBED_PROVIDERS_URL", "https://oembed.com/providers.json"),
			OEmbedDisabled:       !envBool("METADATA_WORKER_OEMBED_ENABLED", true),
		})
		worker = app.NewMetadataWorker(pool, f, app.MetadataWorkerOptions{
			Concurrency:  envInt("METADATA_WORKER_CONCURRENCY", 4),
			MaxAttempts:  envInt("METADATA_WORKER_MAX_ATTEMPTS", 3),
			RetryBackoff: time.Duration(envInt("METADATA_WORKER_RETRY_INITIAL_BACKOFF_MS", 250)) * time.Millisecond,
		})
	}

	server := app.NewServer(cfg, pool, worker)
	server.RunBackground(ctx)
	if worker != nil {
		go worker.Run(ctx)
	}

	httpServer := &http.Server{
		Addr:              ":" + env("PORT", "8080"),
		Handler:           server,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Printf("bookmarket-core listening on %s (metadata worker: %v)", httpServer.Addr, worker != nil)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
	case err := <-errCh:
		return err
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return httpServer.Shutdown(shutdownCtx)
}
