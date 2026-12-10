package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type collectionItemDTO struct {
	ID       string      `json:"id"`
	Position int         `json:"position"`
	Note     *string     `json:"note"`
	Bookmark BookmarkDTO `json:"bookmark"`
}

type collectionDTO struct {
	ID          string              `json:"id"`
	Title       string              `json:"title"`
	Description *string             `json:"description"`
	Visibility  string              `json:"visibility"`
	Items       []collectionItemDTO `json:"items"`
	CreatedAt   JTime               `json:"createdAt"`
	UpdatedAt   JTime               `json:"updatedAt"`
}

type listingDTO struct {
	ID            string  `json:"id"`
	SellerUserID  string  `json:"sellerUserId"`
	CollectionID  string  `json:"collectionId"`
	Status        string  `json:"status"`
	Slug          *string `json:"slug"`
	Title         string  `json:"title"`
	Description   *string `json:"description"`
	PriceCents    int     `json:"priceCents"`
	Currency      string  `json:"currency"`
	LatestVersion *int    `json:"latestVersion"`
	PublishedAt   *JTime  `json:"publishedAt"`
	CreatedAt     JTime   `json:"createdAt"`
	UpdatedAt     JTime   `json:"updatedAt"`
}

type listingVersionDTO struct {
	ID           string          `json:"id"`
	ListingID    string          `json:"listingId"`
	Version      int             `json:"version"`
	CollectionID string          `json:"collectionId"`
	Snapshot     json.RawMessage `json:"snapshot"`
	PriceCents   int             `json:"priceCents"`
	Currency     string          `json:"currency"`
	CreatedAt    JTime           `json:"createdAt"`
}

type purchaseDTO struct {
	ID             string `json:"id"`
	BuyerUserID    string `json:"buyerUserId"`
	ListingID      string `json:"listingId"`
	ListingVersion string `json:"listingVersionId"`
	Status         string `json:"status"`
	AmountCents    int    `json:"amountCents"`
	Currency       string `json:"currency"`
	PurchasedAt    *JTime `json:"purchasedAt"`
	CreatedAt      JTime  `json:"createdAt"`
}

type accessGrantDTO struct {
	ID               string  `json:"id"`
	UserID           string  `json:"userId"`
	ListingVersionID string  `json:"listingVersionId"`
	PurchaseID       *string `json:"purchaseId"`
	Source           string  `json:"source"`
	ExpiresAt        *JTime  `json:"expiresAt"`
	RevokedAt        *JTime  `json:"revokedAt"`
	CreatedAt        JTime   `json:"createdAt"`
}

var (
	errCollectionNotFound = apiErr(http.StatusNotFound, "COLLECTION_NOT_FOUND", "Collection not found")
	errListingNotFound    = apiErr(http.StatusNotFound, "LISTING_NOT_FOUND", "Listing not found")
)

const collectionColumns = "id::text, title, description, visibility::text, created_at, updated_at"

func (s *Server) scanCollection(ctx context.Context, q queryer, row pgx.Row) (*collectionDTO, error) {
	var c collectionDTO
	var created, updated time.Time
	if err := row.Scan(&c.ID, &c.Title, &c.Description, &c.Visibility, &created, &updated); err != nil {
		return nil, err
	}
	c.CreatedAt, c.UpdatedAt = JTime(created), JTime(updated)
	items, err := loadCollectionItems(ctx, q, c.ID)
	if err != nil {
		return nil, err
	}
	c.Items = items
	return &c, nil
}

func loadCollectionItems(ctx context.Context, q queryer, collectionID string) ([]collectionItemDTO, error) {
	rows, err := q.Query(ctx, `SELECT ci.id::text, ci.position, ci.note, `+bookmarkColumns+`
		FROM collection_items ci
		JOIN bookmarks b ON b.id = ci.bookmark_id
		LEFT JOIN bookmark_metadata bm ON bm.bookmark_id = b.id
		LEFT JOIN categories c ON c.id = b.category_id
		WHERE ci.collection_id = $1::uuid AND b.deleted_at IS NULL
		ORDER BY ci.position ASC, ci.id ASC`, collectionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []collectionItemDTO{}
	for rows.Next() {
		var item collectionItemDTO
		b, err := scanBookmark(rows, &item.ID, &item.Position, &item.Note)
		if err != nil {
			return nil, err
		}
		item.Bookmark = *b
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Server) findOwnedCollection(ctx context.Context, q queryer, ownerID, id string) (*collectionDTO, error) {
	rows, err := q.Query(ctx, `SELECT `+collectionColumns+` FROM collections
		WHERE owner_user_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL LIMIT 1`, ownerID, id)
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		rows.Close()
		return nil, rows.Err()
	}
	var c collectionDTO
	var created, updated time.Time
	err = rows.Scan(&c.ID, &c.Title, &c.Description, &c.Visibility, &created, &updated)
	rows.Close()
	if err != nil {
		return nil, err
	}
	c.CreatedAt, c.UpdatedAt = JTime(created), JTime(updated)
	if c.Items, err = loadCollectionItems(ctx, q, c.ID); err != nil {
		return nil, err
	}
	return &c, nil
}

func normalizeTitle(v string) (string, error) {
	t := strings.TrimSpace(v)
	if t == "" {
		return "", apiErr(http.StatusBadRequest, "TITLE_REQUIRED", "Title is required")
	}
	return t, nil
}

func normalizeVisibility(v string) (string, error) {
	vis := strings.ToUpper(strings.TrimSpace(v))
	if vis != "PRIVATE" && vis != "PUBLIC" && vis != "UNLISTED" {
		return "", apiErr(http.StatusBadRequest, "COLLECTION_VISIBILITY_INVALID", "Collection visibility is invalid")
	}
	return vis, nil
}

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
var slugInvalid = regexp.MustCompile(`[^a-z0-9-]+`)

func normalizeCurrency(v string) (string, error) {
	c := strings.ToUpper(strings.TrimSpace(v))
	if !currencyPattern.MatchString(c) {
		return "", apiErr(http.StatusBadRequest, "CURRENCY_INVALID", "Currency must be a three-letter ISO code")
	}
	return c, nil
}

func normalizeSlug(v string) (string, error) {
	slug := strings.Trim(slugInvalid.ReplaceAllString(strings.ToLower(strings.TrimSpace(v)), "-"), "-")
	if slug == "" {
		return "", apiErr(http.StatusBadRequest, "LISTING_SLUG_INVALID", "Listing slug is invalid")
	}
	return slug, nil
}

type collectionItemInput struct {
	BookmarkID *string `json:"bookmarkId"`
	Note       *string `json:"note"`
}

func validateItems(items []collectionItemInput) error {
	for i, item := range items {
		if item.BookmarkID == nil || isBlank(*item.BookmarkID) {
			return validationFailed(map[string]string{"items[" + itoa(i) + "].bookmarkId": "must not be blank"})
		}
	}
	return nil
}

func replaceCollectionItems(ctx context.Context, tx pgx.Tx, ownerID, collectionID string, items []collectionItemInput) error {
	ids := make([]string, len(items))
	seen := map[string]bool{}
	for i, item := range items {
		id, err := uuidOr(*item.BookmarkID, "BOOKMARK_ID_INVALID")
		if err != nil {
			return err
		}
		ids[i] = id
	}
	for _, id := range ids {
		if seen[id] {
			return apiErr(http.StatusConflict, "COLLECTION_ITEM_DUPLICATE", "Collection cannot contain duplicate bookmarks")
		}
		seen[id] = true
	}
	for _, id := range ids {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bookmarks
			WHERE user_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL)`, ownerID, id).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return errBookmarkNotFound
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM collection_items WHERE collection_id = $1::uuid", collectionID); err != nil {
		return err
	}
	for i, item := range items {
		if _, err := tx.Exec(ctx, `INSERT INTO collection_items (collection_id, bookmark_id, position, note)
			VALUES ($1::uuid, $2::uuid, $3, $4)`, collectionID, ids[i], i, strPtrNonBlankTrim(item.Note)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) listCollections(r *http.Request) (result, error) {
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	rows, err := s.db.Query(ctx, `SELECT `+collectionColumns+` FROM collections
		WHERE owner_user_id = $1::uuid AND deleted_at IS NULL ORDER BY created_at DESC, id DESC`, u.ID)
	if err != nil {
		return result{}, err
	}
	type row struct {
		c                collectionDTO
		created, updated time.Time
	}
	var all []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.c.ID, &x.c.Title, &x.c.Description, &x.c.Visibility, &x.created, &x.updated); err != nil {
			rows.Close()
			return result{}, err
		}
		all = append(all, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result{}, err
	}
	list := []collectionDTO{}
	for _, x := range all {
		c := x.c
		c.CreatedAt, c.UpdatedAt = JTime(x.created), JTime(x.updated)
		if c.Items, err = loadCollectionItems(ctx, s.db, c.ID); err != nil {
			return result{}, err
		}
		list = append(list, c)
	}
	return ok(list), nil
}

func (s *Server) createCollection(r *http.Request) (result, error) {
	var req struct {
		Title       *string               `json:"title"`
		Description *string               `json:"description"`
		Visibility  *string               `json:"visibility"`
		Items       []collectionItemInput `json:"items"`
	}
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	if req.Title == nil || isBlank(*req.Title) {
		return result{}, validationFailed(map[string]string{"title": "must not be blank"})
	}
	if err := validateItems(req.Items); err != nil {
		return result{}, err
	}
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	title, err := normalizeTitle(*req.Title)
	if err != nil {
		return result{}, err
	}
	visibility := "PRIVATE"
	if req.Visibility != nil {
		visibility = *req.Visibility
	}
	vis, err := normalizeVisibility(visibility)
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	var out *collectionDTO
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO collections (owner_user_id, title, description, visibility)
			VALUES ($1::uuid, $2, $3, $4::collection_visibility) RETURNING id::text`,
			u.ID, title, strPtrNonBlankTrim(req.Description), vis).Scan(&id); err != nil {
			return err
		}
		if err := replaceCollectionItems(ctx, tx, u.ID, id, req.Items); err != nil {
			return err
		}
		var err error
		out, err = s.findOwnedCollection(ctx, tx, u.ID, id)
		return err
	})
	if err != nil {
		return result{}, err
	}
	return ok(out), nil
}

func (s *Server) getCollection(r *http.Request) (result, error) {
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "COLLECTION_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	c, err := s.findOwnedCollection(r.Context(), s.db, u.ID, id)
	if err != nil {
		return result{}, err
	}
	if c == nil {
		return result{}, errCollectionNotFound
	}
	return ok(c), nil
}

func (s *Server) updateCollection(r *http.Request) (result, error) {
	var req struct {
		Title       *string                `json:"title"`
		Description *string                `json:"description"`
		Visibility  *string                `json:"visibility"`
		Items       *[]collectionItemInput `json:"items"`
	}
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	if req.Items != nil {
		if err := validateItems(*req.Items); err != nil {
			return result{}, err
		}
	}
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "COLLECTION_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	var out *collectionDTO
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		existing, err := s.findOwnedCollection(ctx, tx, u.ID, id)
		if err != nil {
			return err
		}
		if existing == nil {
			return errCollectionNotFound
		}
		const where = " WHERE owner_user_id = $2::uuid AND id = $3::uuid AND deleted_at IS NULL"
		if req.Title != nil {
			t, err := normalizeTitle(*req.Title)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE collections SET title = $1"+where, t, u.ID, id); err != nil {
				return err
			}
		}
		if req.Description != nil {
			if _, err := tx.Exec(ctx, "UPDATE collections SET description = $1"+where, strPtrNonBlankTrim(req.Description), u.ID, id); err != nil {
				return err
			}
		}
		if req.Visibility != nil {
			v, err := normalizeVisibility(*req.Visibility)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE collections SET visibility = $1::collection_visibility"+where, v, u.ID, id); err != nil {
				return err
			}
		}
		if req.Items != nil {
			if err := replaceCollectionItems(ctx, tx, u.ID, id, *req.Items); err != nil {
				return err
			}
		}
		out, err = s.findOwnedCollection(ctx, tx, u.ID, id)
		if err == nil && out == nil {
			err = errCollectionNotFound
		}
		return err
	})
	if err != nil {
		return result{}, err
	}
	return ok(out), nil
}

func (s *Server) deleteCollection(r *http.Request) (result, error) {
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	id, err := uuidOr(r.PathValue("id"), "COLLECTION_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	tag, err := s.db.Exec(r.Context(), `UPDATE collections SET deleted_at = now()
		WHERE owner_user_id = $1::uuid AND id = $2::uuid AND deleted_at IS NULL`, u.ID, id)
	if err != nil {
		return result{}, err
	}
	if tag.RowsAffected() == 0 {
		return result{}, errCollectionNotFound
	}
	return noContent(), nil
}

func (s *Server) getPublicCollection(r *http.Request) (result, error) {
	id, err := uuidOr(r.PathValue("id"), "COLLECTION_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	c, err := s.scanCollection(ctx, s.db, s.db.QueryRow(ctx, `SELECT `+collectionColumns+` FROM collections
		WHERE id = $1::uuid AND deleted_at IS NULL
		  AND visibility IN ('PUBLIC'::collection_visibility, 'UNLISTED'::collection_visibility) LIMIT 1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return result{}, errCollectionNotFound
	}
	if err != nil {
		return result{}, err
	}
	return ok(c), nil
}

// ---- listings ----

const listingColumns = `ml.id::text, ml.seller_user_id::text, ml.collection_id::text, ml.status::text, ml.slug,
	ml.title, ml.description, ml.price_cents, ml.currency,
	(SELECT max(lv.version) FROM listing_versions lv WHERE lv.listing_id = ml.id),
	ml.published_at, ml.created_at, ml.updated_at`

func scanListing(row pgx.Row) (*listingDTO, error) {
	var l listingDTO
	var published *time.Time
	var created, updated time.Time
	if err := row.Scan(&l.ID, &l.SellerUserID, &l.CollectionID, &l.Status, &l.Slug, &l.Title, &l.Description,
		&l.PriceCents, &l.Currency, &l.LatestVersion, &published, &created, &updated); err != nil {
		return nil, err
	}
	l.PublishedAt = jtimePtr(published)
	l.CreatedAt, l.UpdatedAt = JTime(created), JTime(updated)
	return &l, nil
}

func collectListings(rows pgx.Rows, err error) ([]listingDTO, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []listingDTO{}
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *l)
	}
	return list, rows.Err()
}

const listingVersionColumns = `lv.id::text, lv.listing_id::text, lv.version, lv.collection_id::text, lv.snapshot::text,
	lv.price_cents, lv.currency, lv.created_at`

func scanListingVersion(row pgx.Row) (*listingVersionDTO, error) {
	var v listingVersionDTO
	var snapshot string
	var created time.Time
	if err := row.Scan(&v.ID, &v.ListingID, &v.Version, &v.CollectionID, &snapshot, &v.PriceCents, &v.Currency, &created); err != nil {
		return nil, err
	}
	v.Snapshot = json.RawMessage(snapshot)
	v.CreatedAt = JTime(created)
	return &v, nil
}

func (s *Server) listPublishedListings(r *http.Request) (result, error) {
	list, err := collectListings(s.db.Query(r.Context(), `SELECT `+listingColumns+` FROM marketplace_listings ml
		WHERE ml.status = 'PUBLISHED'::listing_status
		ORDER BY ml.published_at DESC NULLS LAST, ml.created_at DESC, ml.id DESC`))
	if err != nil {
		return result{}, err
	}
	return ok(list), nil
}

func (s *Server) createListing(r *http.Request) (result, error) {
	var req struct {
		CollectionID *string `json:"collectionId"`
		Title        *string `json:"title"`
		Description  *string `json:"description"`
		PriceCents   *int    `json:"priceCents"`
		Currency     *string `json:"currency"`
		Slug         *string `json:"slug"`
	}
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	fields := map[string]string{}
	if req.CollectionID == nil || isBlank(*req.CollectionID) {
		fields["collectionId"] = "must not be blank"
	}
	if req.Title == nil || isBlank(*req.Title) {
		fields["title"] = "must not be blank"
	}
	price := 0
	if req.PriceCents != nil {
		price = *req.PriceCents
	}
	if price < 0 {
		fields["priceCents"] = "must be greater than or equal to 0"
	}
	currency := "USD"
	if req.Currency != nil {
		currency = *req.Currency
	}
	if n := len([]rune(currency)); n != 3 {
		fields["currency"] = "size must be between 3 and 3"
	}
	if len(fields) > 0 {
		return result{}, validationFailed(fields)
	}
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	collectionID, err := uuidOr(*req.CollectionID, "COLLECTION_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	c, err := s.findOwnedCollection(ctx, s.db, u.ID, collectionID)
	if err != nil {
		return result{}, err
	}
	if c == nil {
		return result{}, errCollectionNotFound
	}
	var slug *string
	if req.Slug != nil {
		sl, err := normalizeSlug(*req.Slug)
		if err != nil {
			return result{}, err
		}
		slug = &sl
	}
	title, err := normalizeTitle(*req.Title)
	if err != nil {
		return result{}, err
	}
	cur, err := normalizeCurrency(currency)
	if err != nil {
		return result{}, err
	}
	var listingID string
	err = s.db.QueryRow(ctx, `INSERT INTO marketplace_listings
		(seller_user_id, collection_id, status, slug, title, description, price_cents, currency)
		VALUES ($1::uuid, $2::uuid, 'DRAFT'::listing_status, $3, $4, $5, $6, $7) RETURNING id::text`,
		u.ID, collectionID, slug, title, strPtrNonBlankTrim(req.Description), price, cur).Scan(&listingID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return result{}, apiErr(http.StatusConflict, "LISTING_SLUG_TAKEN", "Listing slug is already taken")
		}
		return result{}, err
	}
	l, err := scanListing(s.db.QueryRow(ctx, `SELECT `+listingColumns+` FROM marketplace_listings ml
		WHERE ml.seller_user_id = $1::uuid AND ml.id = $2::uuid LIMIT 1`, u.ID, listingID))
	if err != nil {
		return result{}, err
	}
	return ok(l), nil
}

func (s *Server) publishListing(r *http.Request) (result, error) {
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	listingID, err := uuidOr(r.PathValue("id"), "LISTING_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	var out *listingVersionDTO
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		l, err := scanListing(tx.QueryRow(ctx, `SELECT `+listingColumns+` FROM marketplace_listings ml
			WHERE ml.seller_user_id = $1::uuid AND ml.id = $2::uuid LIMIT 1`, u.ID, listingID))
		if errors.Is(err, pgx.ErrNoRows) {
			return errListingNotFound
		}
		if err != nil {
			return err
		}
		c, err := s.findOwnedCollection(ctx, tx, u.ID, l.CollectionID)
		if err != nil {
			return err
		}
		if c == nil {
			return errCollectionNotFound
		}
		if c.Visibility == "PRIVATE" {
			return apiErr(http.StatusConflict, "COLLECTION_NOT_PUBLIC", "Collection must be public or unlisted before publishing")
		}
		var version int
		if err := tx.QueryRow(ctx, "SELECT COALESCE(max(version), 0) + 1 FROM listing_versions WHERE listing_id = $1::uuid", listingID).Scan(&version); err != nil {
			return err
		}
		items := make([]map[string]any, 0, len(c.Items))
		for _, it := range c.Items {
			items = append(items, map[string]any{
				"bookmarkId": it.Bookmark.ID, "position": it.Position, "note": it.Note, "url": it.Bookmark.URL,
				"title": it.Bookmark.Title, "description": it.Bookmark.Description, "faviconUrl": it.Bookmark.FaviconURL,
			})
		}
		snapshot, _ := json.Marshal(map[string]any{
			"collectionId": c.ID, "title": c.Title, "description": c.Description, "visibility": c.Visibility, "items": items,
		})
		var versionID string
		if err := tx.QueryRow(ctx, `INSERT INTO listing_versions (listing_id, version, collection_id, snapshot, price_cents, currency)
			VALUES ($1::uuid, $2, $3::uuid, $4::jsonb, $5, $6) RETURNING id::text`,
			listingID, version, c.ID, string(snapshot), l.PriceCents, l.Currency).Scan(&versionID); err != nil {
			return err
		}
		baseSlug, err := normalizeSlug(l.Title)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE marketplace_listings
			SET status = 'PUBLISHED'::listing_status, published_at = COALESCE(published_at, now()), slug = COALESCE(slug, $1)
			WHERE seller_user_id = $2::uuid AND id = $3::uuid`, baseSlug+"-"+listingID[:8], u.ID, listingID); err != nil {
			return err
		}
		out, err = scanListingVersion(tx.QueryRow(ctx, `SELECT `+listingVersionColumns+` FROM listing_versions lv WHERE lv.id = $1::uuid`, versionID))
		return err
	})
	if err != nil {
		return result{}, err
	}
	return ok(out), nil
}

func (s *Server) findPublishedListing(ctx context.Context, q queryer, slugOrID string) (*listingDTO, error) {
	var id *string
	if v, okID := parseUUID(slugOrID); okID {
		id = &v
	}
	l, err := scanListing(q.QueryRow(ctx, `SELECT `+listingColumns+` FROM marketplace_listings ml
		WHERE ml.status = 'PUBLISHED'::listing_status
		  AND (ml.slug = $1 OR ($2::uuid IS NOT NULL AND ml.id = $2::uuid)) LIMIT 1`, slugOrID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errListingNotFound
	}
	return l, err
}

func latestListingVersion(ctx context.Context, q queryer, listingID string) (*listingVersionDTO, error) {
	v, err := scanListingVersion(q.QueryRow(ctx, `SELECT `+listingVersionColumns+` FROM listing_versions lv
		WHERE lv.listing_id = $1::uuid ORDER BY lv.version DESC LIMIT 1`, listingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return v, err
}

func (s *Server) getPublishedListing(r *http.Request) (result, error) {
	l, err := s.findPublishedListing(r.Context(), s.db, r.PathValue("slugOrId"))
	if err != nil {
		return result{}, err
	}
	return ok(l), nil
}

func (s *Server) latestListingVersion(r *http.Request) (result, error) {
	ctx := r.Context()
	l, err := s.findPublishedListing(ctx, s.db, r.PathValue("slugOrId"))
	if err != nil {
		return result{}, err
	}
	v, err := latestListingVersion(ctx, s.db, l.ID)
	if err != nil {
		return result{}, err
	}
	if v == nil {
		return result{}, apiErr(http.StatusNotFound, "LISTING_VERSION_NOT_FOUND", "Listing version not found")
	}
	return ok(v), nil
}

const purchaseColumns = `p.id::text, p.buyer_user_id::text, p.listing_id::text, p.listing_version_id::text,
	p.status::text, p.amount_cents, p.currency, p.purchased_at, p.created_at`

func scanPurchase(row pgx.Row) (*purchaseDTO, error) {
	var p purchaseDTO
	var purchased *time.Time
	var created time.Time
	if err := row.Scan(&p.ID, &p.BuyerUserID, &p.ListingID, &p.ListingVersion, &p.Status, &p.AmountCents, &p.Currency, &purchased, &created); err != nil {
		return nil, err
	}
	p.PurchasedAt = jtimePtr(purchased)
	p.CreatedAt = JTime(created)
	return &p, nil
}

func (s *Server) purchaseListing(r *http.Request) (result, error) {
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	listingID, err := uuidOr(r.PathValue("id"), "LISTING_ID_INVALID")
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	var out *purchaseDTO
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		l, err := s.findPublishedListing(ctx, tx, listingID)
		if err != nil {
			return err
		}
		v, err := latestListingVersion(ctx, tx, listingID)
		if err != nil {
			return err
		}
		if v == nil {
			return apiErr(http.StatusConflict, "LISTING_VERSION_NOT_FOUND", "Listing has no published version")
		}
		if v.PriceCents != 0 {
			return apiErr(http.StatusPaymentRequired, "PAYMENT_NOT_CONFIGURED", "Paid marketplace checkout is not configured")
		}
		var granted bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM access_grants
			WHERE user_id = $1::uuid AND listing_version_id = $2::uuid AND revoked_at IS NULL)`, u.ID, v.ID).Scan(&granted); err != nil {
			return err
		}
		if granted {
			return apiErr(http.StatusConflict, "ACCESS_ALREADY_GRANTED", "Access has already been granted")
		}
		var purchaseID string
		if err := tx.QueryRow(ctx, `INSERT INTO purchases
			(buyer_user_id, listing_id, listing_version_id, status, amount_cents, currency, purchased_at)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'PAID'::purchase_status, 0, $4, now()) RETURNING id::text`,
			u.ID, l.ID, v.ID, v.Currency).Scan(&purchaseID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO access_grants (user_id, listing_version_id, purchase_id, source)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'PURCHASE'::access_grant_source) ON CONFLICT DO NOTHING`,
			u.ID, v.ID, purchaseID); err != nil {
			return err
		}
		out, err = scanPurchase(tx.QueryRow(ctx, `SELECT `+purchaseColumns+` FROM purchases p WHERE p.id = $1::uuid`, purchaseID))
		return err
	})
	if err != nil {
		return result{}, err
	}
	return ok(out), nil
}

func (s *Server) listPurchases(r *http.Request) (result, error) {
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	rows, err := s.db.Query(r.Context(), `SELECT `+purchaseColumns+` FROM purchases p
		WHERE p.buyer_user_id = $1::uuid ORDER BY p.created_at DESC, p.id DESC`, u.ID)
	if err != nil {
		return result{}, err
	}
	defer rows.Close()
	list := []purchaseDTO{}
	for rows.Next() {
		p, err := scanPurchase(rows)
		if err != nil {
			return result{}, err
		}
		list = append(list, *p)
	}
	return ok(list), rows.Err()
}

func (s *Server) listAccessGrants(r *http.Request) (result, error) {
	u, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	rows, err := s.db.Query(r.Context(), `SELECT ag.id::text, ag.user_id::text, ag.listing_version_id::text,
		ag.purchase_id::text, ag.source::text, ag.expires_at, ag.revoked_at, ag.created_at
		FROM access_grants ag WHERE ag.user_id = $1::uuid AND ag.revoked_at IS NULL
		ORDER BY ag.created_at DESC, ag.id DESC`, u.ID)
	if err != nil {
		return result{}, err
	}
	defer rows.Close()
	list := []accessGrantDTO{}
	for rows.Next() {
		var g accessGrantDTO
		var expires, revoked *time.Time
		var created time.Time
		if err := rows.Scan(&g.ID, &g.UserID, &g.ListingVersionID, &g.PurchaseID, &g.Source, &expires, &revoked, &created); err != nil {
			return result{}, err
		}
		g.ExpiresAt, g.RevokedAt, g.CreatedAt = jtimePtr(expires), jtimePtr(revoked), JTime(created)
		list = append(list, g)
	}
	return ok(list), rows.Err()
}
