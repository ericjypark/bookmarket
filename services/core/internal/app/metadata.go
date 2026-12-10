package app

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/eric-jy-park/bookmarket-v2/services/core/internal/fetcher"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MetadataJob replaces the Kafka metadata.fetch.requested event.
type MetadataJob struct {
	BookmarkID string
	URL        string
	Version    int
}

type metadataFetcher interface {
	Fetch(ctx context.Context, rawURL string) (fetcher.Result, error)
}

// MetadataWorker runs metadata fetches in-process with a bounded pool.
// Postgres stays the source of truth: every job is just "bookmark X at
// metadata version V is PENDING", so a periodic sweep re-enqueues anything
// that was PENDING when the process restarted or when the queue was full.
type MetadataWorker struct {
	db           *pgxpool.Pool
	fetcher      metadataFetcher
	concurrency  int
	maxAttempts  int
	retryBackoff time.Duration
	jobs         chan MetadataJob
	onApplied    func()

	mu       sync.Mutex
	inFlight map[string]int // bookmarkID -> version queued or running
}

type MetadataWorkerOptions struct {
	Concurrency  int
	MaxAttempts  int
	RetryBackoff time.Duration
	QueueSize    int
}

func NewMetadataWorker(db *pgxpool.Pool, f metadataFetcher, opts MetadataWorkerOptions) *MetadataWorker {
	if opts.Concurrency < 1 {
		opts.Concurrency = 4
	}
	if opts.MaxAttempts < 1 {
		opts.MaxAttempts = 1
	}
	if opts.QueueSize < 1 {
		opts.QueueSize = 1024
	}
	return &MetadataWorker{
		db: db, fetcher: f, concurrency: opts.Concurrency, maxAttempts: opts.MaxAttempts,
		retryBackoff: opts.RetryBackoff, jobs: make(chan MetadataJob, opts.QueueSize),
		inFlight: make(map[string]int),
	}
}

// Enqueue never blocks the request path; a full queue is recovered by the sweep.
func (w *MetadataWorker) Enqueue(job MetadataJob) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if v, ok := w.inFlight[job.BookmarkID]; ok && v >= job.Version {
		w.mu.Unlock()
		return
	}
	w.inFlight[job.BookmarkID] = job.Version
	w.mu.Unlock()
	select {
	case w.jobs <- job:
	default:
		w.finish(job)
		log.Printf("metadata queue full; bookmark %s will be picked up by the sweep", job.BookmarkID)
	}
}

func (w *MetadataWorker) finish(job MetadataJob) {
	w.mu.Lock()
	if v, ok := w.inFlight[job.BookmarkID]; ok && v == job.Version {
		delete(w.inFlight, job.BookmarkID)
	}
	w.mu.Unlock()
}

func (w *MetadataWorker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < w.concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-w.jobs:
					w.process(ctx, job)
					w.finish(job)
				}
			}
		}()
	}
	w.sweep(ctx, 0)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-ticker.C:
			w.sweep(ctx, 30*time.Second)
		}
	}
}

// sweep enqueues PENDING bookmarks whose metadata row is older than minAge.
func (w *MetadataWorker) sweep(ctx context.Context, minAge time.Duration) {
	rows, err := w.db.Query(ctx, `
		SELECT b.id::text, b.url, bm.version
		FROM bookmark_metadata bm JOIN bookmarks b ON b.id = bm.bookmark_id
		WHERE bm.status = 'PENDING'::metadata_status AND b.deleted_at IS NULL
		  AND bm.updated_at < now() - make_interval(secs => $1)
		ORDER BY bm.updated_at ASC
		LIMIT 500`, minAge.Seconds())
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("metadata sweep failed: %v", err)
		}
		return
	}
	var jobs []MetadataJob
	for rows.Next() {
		var j MetadataJob
		if err := rows.Scan(&j.BookmarkID, &j.URL, &j.Version); err == nil {
			jobs = append(jobs, j)
		}
	}
	rows.Close()
	for _, j := range jobs {
		w.Enqueue(j)
	}
}

func (w *MetadataWorker) process(ctx context.Context, job MetadataJob) {
	res, err := w.fetchWithRetries(ctx, job.URL)
	if errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err != nil {
		code, message := "FETCH_FAILED", err.Error()
		var fe fetcher.FetchError
		if errors.As(err, &fe) {
			code, message = fe.Code, fe.Message
		}
		_, dbErr := w.db.Exec(writeCtx, `
			UPDATE bookmark_metadata
			SET status = 'FAILED'::metadata_status, failure_code = $3, failure_message = $4,
			    fetched_at = now(), updated_at = now()
			WHERE bookmark_id = $1::uuid AND version = $2`,
			job.BookmarkID, job.Version, code, truncateUTF8(message, 500))
		if dbErr != nil {
			log.Printf("metadata failure write failed bookmark=%s: %v", job.BookmarkID, dbErr)
			return
		}
	} else {
		_, dbErr := w.db.Exec(writeCtx, `
			UPDATE bookmark_metadata
			SET status = 'READY'::metadata_status,
			    title = NULLIF($3, ''), description = NULLIF($4, ''),
			    favicon_url = NULLIF($5, ''), canonical_url = NULLIF($6, ''),
			    failure_code = NULL, failure_message = NULL,
			    fetched_at = $7, updated_at = now()
			WHERE bookmark_id = $1::uuid AND version = $2`,
			job.BookmarkID, job.Version, res.Title, res.Description, res.FaviconURL, res.CanonicalURL, res.FetchedAt)
		if dbErr != nil {
			log.Printf("metadata result write failed bookmark=%s: %v", job.BookmarkID, dbErr)
			return
		}
	}
	if w.onApplied != nil {
		w.onApplied()
	}
}

func (w *MetadataWorker) fetchWithRetries(ctx context.Context, rawURL string) (fetcher.Result, error) {
	var lastErr error
	backoff := w.retryBackoff
	for attempt := 1; attempt <= w.maxAttempts; attempt++ {
		res, err := w.fetcher.Fetch(ctx, rawURL)
		if err == nil {
			return res, nil
		}
		lastErr = err
		retryable := true
		var fe fetcher.FetchError
		if errors.As(err, &fe) {
			retryable = fe.Retryable
		}
		if !retryable || attempt == w.maxAttempts {
			return fetcher.Result{}, err
		}
		if backoff > 0 {
			t := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return fetcher.Result{}, ctx.Err()
			case <-t.C:
			}
			backoff *= 2
		}
	}
	return fetcher.Result{}, lastErr
}

func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
