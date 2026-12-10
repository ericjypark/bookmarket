package app

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type CategoryDTO struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt JTime  `json:"createdAt"`
	UpdatedAt JTime  `json:"updatedAt"`
}

type BookmarkDTO struct {
	ID                string       `json:"id"`
	URL               string       `json:"url"`
	Title             *string      `json:"title"`
	Description       *string      `json:"description"`
	FaviconURL        *string      `json:"faviconUrl"`
	MetadataStatus    string       `json:"metadataStatus"`
	MetadataUpdatedAt *JTime       `json:"metadataUpdatedAt"`
	CreatedAt         JTime        `json:"createdAt"`
	UpdatedAt         JTime        `json:"updatedAt"`
	Category          *CategoryDTO `json:"category"`
}

const bookmarkColumns = `
	b.id::text,
	b.url,
	COALESCE(b.title_override, bm.title, b.url),
	COALESCE(b.description_override, bm.description),
	bm.favicon_url,
	COALESCE(bm.status::text, 'PENDING'),
	bm.updated_at,
	b.created_at,
	b.updated_at,
	c.id::text,
	c.name,
	c.created_at,
	c.updated_at`

const bookmarkFrom = `
	FROM bookmarks b
	LEFT JOIN bookmark_metadata bm ON bm.bookmark_id = b.id
	LEFT JOIN categories c ON c.id = b.category_id`

// scanBookmark scans bookmarkColumns, optionally preceded by extra destinations.
func scanBookmark(row pgx.Row, extra ...any) (*BookmarkDTO, error) {
	var b BookmarkDTO
	var metaUpdated *time.Time
	var created, updated time.Time
	var catID, catName *string
	var catCreated, catUpdated *time.Time
	dest := append(extra, &b.ID, &b.URL, &b.Title, &b.Description, &b.FaviconURL, &b.MetadataStatus,
		&metaUpdated, &created, &updated, &catID, &catName, &catCreated, &catUpdated)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	b.MetadataUpdatedAt = jtimePtr(metaUpdated)
	b.CreatedAt = JTime(created)
	b.UpdatedAt = JTime(updated)
	if catID != nil {
		b.Category = &CategoryDTO{ID: *catID, Name: deref(catName), CreatedAt: JTime(*catCreated), UpdatedAt: JTime(*catUpdated)}
	}
	return &b, nil
}

func collectBookmarks(rows pgx.Rows, err error) ([]BookmarkDTO, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []BookmarkDTO{}
	for rows.Next() {
		b, err := scanBookmark(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *b)
	}
	return list, rows.Err()
}

func (s *Server) listBookmarksFor(ctx context.Context, userID, category string) ([]BookmarkDTO, error) {
	if isBlank(category) {
		return collectBookmarks(s.db.Query(ctx, `SELECT `+bookmarkColumns+bookmarkFrom+`
			WHERE b.user_id = $1::uuid AND b.deleted_at IS NULL
			ORDER BY b.created_at DESC, b.id DESC`, userID))
	}
	return collectBookmarks(s.db.Query(ctx, `SELECT `+bookmarkColumns+bookmarkFrom+`
		WHERE b.user_id = $1::uuid AND b.deleted_at IS NULL AND lower(c.name) = lower($2)
		ORDER BY b.created_at DESC, b.id DESC`, userID, strings.TrimSpace(category)))
}

func (s *Server) findBookmark(ctx context.Context, userID, id string) (*BookmarkDTO, error) {
	b, err := scanBookmark(s.db.QueryRow(ctx, `SELECT `+bookmarkColumns+bookmarkFrom+`
		WHERE b.user_id = $1::uuid AND b.id = $2::uuid AND b.deleted_at IS NULL LIMIT 1`, userID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

var errBookmarkNotFound = apiErr(http.StatusNotFound, "BOOKMARK_NOT_FOUND", "Bookmark not found")
var errCategoryNotFound = apiErr(http.StatusNotFound, "CATEGORY_NOT_FOUND", "Category not found")

func (s *Server) getBookmarkOr404(ctx context.Context, userID, id string) (*BookmarkDTO, error) {
	b, err := s.findBookmark(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, errBookmarkNotFound
	}
	return b, nil
}

func (s *Server) listBookmarks(r *http.Request) (result, error) {
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksRead)
	if err != nil {
		return result{}, err
	}
	list, err := s.listBookmarksFor(r.Context(), u.ID, r.URL.Query().Get("category"))
	if err != nil {
		return result{}, err
	}
	return ok(list), nil
}

func (s *Server) getBookmark(r *http.Request) (result, error) {
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksRead)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "BOOKMARK_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	b, err := s.getBookmarkOr404(r.Context(), u.ID, id)
	if err != nil {
		return result{}, err
	}
	return ok(b), nil
}

func (s *Server) categoryIDByName(ctx context.Context, userID, name string) (string, error) {
	c, err := s.findCategoryByName(ctx, userID, name)
	if err != nil {
		return "", err
	}
	if c == nil {
		return "", errCategoryNotFound
	}
	return c.ID, nil
}

type createBookmarkRequest struct {
	URL          *string `json:"url"`
	CategoryName *string `json:"categoryName"`
}

func (s *Server) createBookmark(r *http.Request) (result, error) {
	var req createBookmarkRequest
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	if req.URL == nil || isBlank(*req.URL) {
		return result{}, validationFailed(map[string]string{"url": "must not be blank"})
	}
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksWrite)
	if err != nil {
		return result{}, err
	}
	command, _ := json.Marshal(map[string]any{"url": req.URL, "categoryName": req.CategoryName})
	return s.idempotent(r, u.ID, command, http.StatusOK, func() (any, error) {
		ctx := r.Context()
		var categoryID *string
		if req.CategoryName != nil && !isBlank(*req.CategoryName) {
			id, err := s.categoryIDByName(ctx, u.ID, *req.CategoryName)
			if err != nil {
				return nil, err
			}
			categoryID = &id
		}
		normalized, err := normalizeBookmarkURL(*req.URL)
		if err != nil {
			return nil, err
		}
		var created *BookmarkDTO
		err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
			var id string
			err := tx.QueryRow(ctx, `
				INSERT INTO bookmarks (user_id, category_id, url, normalized_url)
				VALUES ($1::uuid, $2::uuid, $3, $4) RETURNING id::text`,
				u.ID, categoryID, normalized.original, normalized.normalized).Scan(&id)
			if err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23505" {
					return apiErr(http.StatusConflict, "BOOKMARK_ALREADY_EXISTS", "Bookmark already exists")
				}
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO bookmark_metadata (bookmark_id, status, version)
				VALUES ($1::uuid, 'PENDING'::metadata_status, 1)`, id); err != nil {
				return err
			}
			created, err = scanBookmark(tx.QueryRow(ctx, `SELECT `+bookmarkColumns+bookmarkFrom+`
				WHERE b.user_id = $1::uuid AND b.id = $2::uuid AND b.deleted_at IS NULL LIMIT 1`, u.ID, id))
			return err
		})
		if err != nil {
			return nil, err
		}
		s.metadata.Enqueue(MetadataJob{BookmarkID: created.ID, URL: created.URL, Version: 1})
		s.evictPublicProfiles()
		return created, nil
	})
}

type updateBookmarkRequest struct {
	Title        *string `json:"title"`
	CategoryName *string `json:"categoryName"`
}

func (s *Server) setBookmarkCategory(ctx context.Context, userID, id string, categoryID *string) (*BookmarkDTO, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE bookmarks SET category_id = $1::uuid
		WHERE user_id = $2::uuid AND id = $3::uuid AND deleted_at IS NULL`, categoryID, userID, id)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errBookmarkNotFound
	}
	return s.getBookmarkOr404(ctx, userID, id)
}

func (s *Server) updateBookmark(r *http.Request) (result, error) {
	var req updateBookmarkRequest
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksWrite)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "BOOKMARK_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	b, err := s.getBookmarkOr404(ctx, u.ID, id)
	if err != nil {
		return result{}, err
	}
	changed := false
	if req.Title != nil {
		tag, err := s.db.Exec(ctx, `
			UPDATE bookmarks SET title_override = $1
			WHERE user_id = $2::uuid AND id = $3::uuid AND deleted_at IS NULL`, strPtrNonBlankTrim(req.Title), u.ID, id)
		if err != nil {
			return result{}, err
		}
		if tag.RowsAffected() == 0 {
			return result{}, errBookmarkNotFound
		}
		if b, err = s.getBookmarkOr404(ctx, u.ID, id); err != nil {
			return result{}, err
		}
		changed = true
	}
	if req.CategoryName != nil {
		var categoryID *string
		if !isBlank(*req.CategoryName) {
			cid, err := s.categoryIDByName(ctx, u.ID, *req.CategoryName)
			if err != nil {
				return result{}, err
			}
			categoryID = &cid
		}
		if b, err = s.setBookmarkCategory(ctx, u.ID, id, categoryID); err != nil {
			return result{}, err
		}
		changed = true
	}
	if changed {
		s.evictPublicProfiles()
	}
	return ok(b), nil
}

func (s *Server) updateBookmarkCategory(r *http.Request) (result, error) {
	var req struct {
		CategoryID *string `json:"categoryId"`
	}
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksWrite)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "BOOKMARK_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	var categoryID *string
	if req.CategoryID != nil {
		cid, err := uuidOr(*req.CategoryID, "CATEGORY_ID_INVALID")
		if err != nil {
			return result{}, err
		}
		c, err := s.findCategoryByID(r.Context(), u.ID, cid)
		if err != nil {
			return result{}, err
		}
		if c == nil {
			return result{}, errCategoryNotFound
		}
		categoryID = &cid
	}
	b, err := s.setBookmarkCategory(r.Context(), u.ID, id, categoryID)
	if err != nil {
		return result{}, err
	}
	s.evictPublicProfiles()
	return ok(b), nil
}

type metadataJobStatusDTO struct {
	BookmarkID      string `json:"bookmarkId"`
	MetadataStatus  string `json:"metadataStatus"`
	MetadataVersion int    `json:"metadataVersion"`
}

func (s *Server) refetchMetadata(r *http.Request) (result, error) {
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksWrite)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "BOOKMARK_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	command, _ := json.Marshal(map[string]string{"bookmarkId": id})
	return s.idempotent(r, u.ID, command, http.StatusAccepted, func() (any, error) {
		ctx := r.Context()
		b, err := s.getBookmarkOr404(ctx, u.ID, id)
		if err != nil {
			return nil, err
		}
		var version int
		err = s.db.QueryRow(ctx, `
			INSERT INTO bookmark_metadata (bookmark_id, status, version)
			VALUES ($1::uuid, 'PENDING'::metadata_status, 1)
			ON CONFLICT (bookmark_id) DO UPDATE
			SET status = 'PENDING'::metadata_status,
			    version = bookmark_metadata.version + 1,
			    failure_code = NULL,
			    failure_message = NULL
			RETURNING version`, id).Scan(&version)
		if err != nil {
			return nil, err
		}
		s.metadata.Enqueue(MetadataJob{BookmarkID: id, URL: b.URL, Version: version})
		s.evictPublicProfiles()
		return metadataJobStatusDTO{BookmarkID: id, MetadataStatus: "PENDING", MetadataVersion: version}, nil
	})
}

func (s *Server) metadataStatus(r *http.Request) (result, error) {
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksRead)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "BOOKMARK_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	var st metadataJobStatusDTO
	err = s.db.QueryRow(r.Context(), `
		SELECT bm.bookmark_id::text, bm.status::text, bm.version
		FROM bookmark_metadata bm JOIN bookmarks b ON b.id = bm.bookmark_id
		WHERE b.user_id = $1::uuid AND b.id = $2::uuid AND b.deleted_at IS NULL LIMIT 1`, u.ID, id).
		Scan(&st.BookmarkID, &st.MetadataStatus, &st.MetadataVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return result{}, errBookmarkNotFound
	}
	if err != nil {
		return result{}, err
	}
	return ok(st), nil
}

func (s *Server) deleteBookmark(r *http.Request) (result, error) {
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksWrite)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "BOOKMARK_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	tag, err := s.db.Exec(r.Context(), `
		UPDATE bookmarks SET deleted_at = now()
		WHERE user_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL`, u.ID, id)
	if err != nil {
		return result{}, err
	}
	if tag.RowsAffected() == 0 {
		return result{}, errBookmarkNotFound
	}
	s.evictPublicProfiles()
	return noContent(), nil
}

// ---- categories ----

func scanCategory(row pgx.Row) (*CategoryDTO, error) {
	var c CategoryDTO
	var created, updated time.Time
	if err := row.Scan(&c.ID, &c.Name, &created, &updated); err != nil {
		return nil, err
	}
	c.CreatedAt, c.UpdatedAt = JTime(created), JTime(updated)
	return &c, nil
}

func (s *Server) listCategoriesFor(ctx context.Context, userID string) ([]CategoryDTO, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id::text, name, created_at, updated_at FROM categories
		WHERE user_id = $1::uuid ORDER BY created_at ASC, id ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []CategoryDTO{}
	for rows.Next() {
		c, err := scanCategory(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *c)
	}
	return list, rows.Err()
}

func (s *Server) findCategoryByName(ctx context.Context, userID, name string) (*CategoryDTO, error) {
	c, err := scanCategory(s.db.QueryRow(ctx, `
		SELECT id::text, name, created_at, updated_at FROM categories
		WHERE user_id = $1::uuid AND lower(name) = lower($2) LIMIT 1`, userID, strings.TrimSpace(name)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func (s *Server) findCategoryByID(ctx context.Context, userID, id string) (*CategoryDTO, error) {
	c, err := scanCategory(s.db.QueryRow(ctx, `
		SELECT id::text, name, created_at, updated_at FROM categories
		WHERE user_id = $1::uuid AND id = $2::uuid LIMIT 1`, userID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func (s *Server) listCategories(r *http.Request) (result, error) {
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksRead)
	if err != nil {
		return result{}, err
	}
	list, err := s.listCategoriesFor(r.Context(), u.ID)
	if err != nil {
		return result{}, err
	}
	return ok(list), nil
}

func decodeCategoryName(r *http.Request) (string, error) {
	var req struct {
		Name *string `json:"name"`
	}
	if err := decodeBody(r, &req, false); err != nil {
		return "", err
	}
	if req.Name == nil || isBlank(*req.Name) {
		return "", validationFailed(map[string]string{"name": "must not be blank"})
	}
	return *req.Name, nil
}

func (s *Server) createCategory(r *http.Request) (result, error) {
	name, err := decodeCategoryName(r)
	if err != nil {
		return result{}, err
	}
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksWrite)
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	existing, err := s.findCategoryByName(ctx, u.ID, name)
	if err != nil {
		return result{}, err
	}
	if existing != nil {
		return result{}, apiErr(http.StatusConflict, "CATEGORY_ALREADY_EXISTS", "Category with name "+name+" already exists")
	}
	c, err := scanCategory(s.db.QueryRow(ctx, `
		INSERT INTO categories (user_id, name) VALUES ($1::uuid, $2)
		RETURNING id::text, name, created_at, updated_at`, u.ID, strings.TrimSpace(name)))
	if err != nil {
		return result{}, err
	}
	s.evictPublicProfiles()
	return ok(c), nil
}

func (s *Server) updateCategory(r *http.Request) (result, error) {
	name, err := decodeCategoryName(r)
	if err != nil {
		return result{}, err
	}
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksWrite)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "CATEGORY_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	existing, err := s.findCategoryByName(ctx, u.ID, name)
	if err != nil {
		return result{}, err
	}
	if existing != nil && existing.ID != id {
		return result{}, apiErr(http.StatusConflict, "CATEGORY_ALREADY_EXISTS", "Category with name "+name+" already exists")
	}
	c, err := scanCategory(s.db.QueryRow(ctx, `
		UPDATE categories SET name = $1 WHERE user_id = $2::uuid AND id = $3::uuid
		RETURNING id::text, name, created_at, updated_at`, strings.TrimSpace(name), u.ID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return result{}, errCategoryNotFound
	}
	if err != nil {
		return result{}, err
	}
	s.evictPublicProfiles()
	return ok(c), nil
}

func (s *Server) deleteCategory(r *http.Request) (result, error) {
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksWrite)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "CATEGORY_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	tag, err := s.db.Exec(r.Context(), "DELETE FROM categories WHERE user_id = $1::uuid AND id = $2::uuid", u.ID, id)
	if err != nil {
		return result{}, err
	}
	if tag.RowsAffected() == 0 {
		return result{}, errCategoryNotFound
	}
	s.evictPublicProfiles()
	return noContent(), nil
}

// ---- search (Postgres replaces the Elasticsearch derived index) ----

func escapeLike(v string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v)
}

func (s *Server) searchBookmarks(r *http.Request) (result, error) {
	q := r.URL.Query()
	if !q.Has("q") {
		return result{}, apiErr(http.StatusBadRequest, "VALIDATION_FAILED", "Required request parameter 'q' is not present")
	}
	u, err := s.currentUserOrAPIToken(r, scopeBookmarksRead)
	if err != nil {
		return result{}, err
	}
	query := strings.ToLower(strings.TrimSpace(q.Get("q")))
	if query == "" {
		return ok([]BookmarkDTO{}), nil
	}
	pattern := "%" + escapeLike(query) + "%"
	// Same semantics as the Elasticsearch query it replaces: case-insensitive
	// substring on title, url or description, newest first, max 50.
	list, err := collectBookmarks(s.db.Query(r.Context(), `SELECT `+bookmarkColumns+bookmarkFrom+`
		WHERE b.user_id = $1::uuid AND b.deleted_at IS NULL
		  AND (lower(COALESCE(b.title_override, bm.title, b.url)) LIKE $2 ESCAPE '\'
		       OR lower(b.url) LIKE $2 ESCAPE '\'
		       OR lower(COALESCE(b.description_override, bm.description, '')) LIKE $2 ESCAPE '\')
		ORDER BY b.created_at DESC, b.id DESC
		LIMIT 50`, u.ID, pattern))
	if err != nil {
		return result{}, err
	}
	return ok(list), nil
}

func (s *Server) rebuildSearch(r *http.Request) (result, error) {
	expected := strings.TrimSpace(s.cfg.SearchRebuildToken)
	if expected == "" {
		return result{}, apiErr(http.StatusNotFound, "NOT_FOUND", "Search rebuild operation is not enabled")
	}
	provided := r.Header.Get("X-Bookmarket-Ops-Token")
	if isBlank(provided) || subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) != 1 {
		return result{}, apiErr(http.StatusUnauthorized, "AUTH_REQUIRED", "Operations token is required")
	}
	// Search reads Postgres directly, so there is no index to rebuild; report
	// the number of searchable bookmarks for compatibility.
	var count int
	if err := s.db.QueryRow(r.Context(), "SELECT count(*) FROM bookmarks WHERE deleted_at IS NULL").Scan(&count); err != nil {
		return result{}, err
	}
	return ok(map[string]int{"indexed": count}), nil
}

// ---- idempotency (replaces the Redis-backed IdempotencyService) ----

type idempotencyRecord struct {
	requestHash string
	completed   bool
	response    []byte
}

func (s *Server) idempotent(r *http.Request, userID string, command []byte, status int, block func() (any, error)) (result, error) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	run := func() (result, error) {
		body, err := block()
		if err != nil {
			return result{}, err
		}
		data, err := json.Marshal(body)
		if err != nil {
			return result{}, err
		}
		return result{status: status, raw: data}, nil
	}
	if key == "" {
		return run()
	}
	recordKey := "idempotency:" + userID + ":" + sha256Hex(key)
	reqHash := sha256Hex(r.Method + "\n" + r.URL.Path + "\n" + r.URL.RawQuery + "\n" + string(command))
	if !s.idempotency.setIfAbsent(recordKey, &idempotencyRecord{requestHash: reqHash}, s.cfg.IdempotencyTTL) {
		v, found := s.idempotency.get(recordKey)
		if !found {
			return result{}, apiErr(http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotent request is already in progress")
		}
		rec := v.(*idempotencyRecord)
		if rec.requestHash != reqHash {
			return result{}, apiErr(http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotency key was reused for a different request")
		}
		if !rec.completed {
			return result{}, apiErr(http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotent request is already in progress")
		}
		return result{status: status, raw: rec.response}, nil
	}
	res, err := run()
	if err != nil {
		s.idempotency.delete(recordKey)
		return result{}, err
	}
	s.idempotency.set(recordKey, &idempotencyRecord{requestHash: reqHash, completed: true, response: res.raw}, s.cfg.IdempotencyTTL)
	return res, nil
}
