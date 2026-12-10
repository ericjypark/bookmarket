package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

var usernamePattern = regexp.MustCompile(`^[a-z]+$`)

const usernameMaxLength = 12

var reservedUsernames = map[string]bool{"www": true, "api": true, "s": true}

func (s *Server) me(r *http.Request) (result, error) {
	u, err := s.currentUserOrAPIToken(r, scopeProfileRead)
	if err != nil {
		return result{}, err
	}
	return ok(u), nil
}

type updateUserRequest struct {
	Username  *string `json:"username"`
	FirstName *string `json:"firstName"`
	LastName  *string `json:"lastName"`
	IsPublic  *bool   `json:"isPublic"`
}

func (s *Server) updateMe(r *http.Request) (result, error) {
	var req updateUserRequest
	if err := decodeBody(r, &req, false); err != nil {
		return result{}, err
	}
	fields := map[string]string{}
	if req.Username != nil {
		if len([]rune(*req.Username)) > 12 {
			fields["username"] = "Username cannot exceed 12 characters"
		} else if !usernamePattern.MatchString(*req.Username) {
			fields["username"] = "Username must contain only lowercase characters"
		}
	}
	if req.FirstName != nil && len([]rune(*req.FirstName)) > 50 {
		fields["firstName"] = "First name cannot exceed 50 characters"
	}
	if req.LastName != nil && len([]rune(*req.LastName)) > 50 {
		fields["lastName"] = "Last name cannot exceed 50 characters"
	}
	if len(fields) > 0 {
		return result{}, validationFailed(fields)
	}
	current, err := s.currentSessionUser(r)
	if err != nil {
		return result{}, err
	}
	ctx := r.Context()
	if req.Username != nil {
		if reservedUsernames[strings.ToLower(*req.Username)] {
			return result{}, apiErr(http.StatusForbidden, "USERNAME_NOT_ALLOWED", "This username is not allowed")
		}
		available, err := s.usernameAvailableForUser(ctx, current.ID, *req.Username)
		if err != nil {
			return result{}, err
		}
		if !available {
			return result{}, apiErr(http.StatusConflict, "USERNAME_TAKEN", "Username already taken")
		}
	}
	var updated *UserProfile
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		u, err := scanUser(tx.QueryRow(ctx, `
			UPDATE users u
			SET username = COALESCE($1, username),
			    first_name = COALESCE($2, first_name),
			    last_name = COALESCE($3, last_name),
			    is_public = COALESCE($4, is_public)
			WHERE id = $5::uuid
			RETURNING `+userColumns, req.Username, req.FirstName, req.LastName, req.IsPublic, current.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return apiErr(http.StatusNotFound, "USER_NOT_FOUND", "User not found")
		}
		if err != nil {
			return err
		}
		var display *string
		parts := []string{}
		if u.FirstName != nil {
			parts = append(parts, *u.FirstName)
		}
		if u.LastName != nil {
			parts = append(parts, *u.LastName)
		}
		if joined := strings.Join(parts, " "); !isBlank(joined) {
			display = &joined
		}
		if _, err := tx.Exec(ctx, `
			UPDATE public_profiles SET username = $1, is_public = $2, display_name = $3
			WHERE user_id = $4::uuid`, u.Username, u.IsPublic, display, current.ID); err != nil {
			return err
		}
		updated = u
		return nil
	})
	if err != nil {
		return result{}, err
	}
	s.evictPublicProfiles()
	return ok(updated), nil
}

func (s *Server) usernameAvailableForUser(ctx context.Context, userID, username string) (bool, error) {
	var current *string
	if err := s.db.QueryRow(ctx, "SELECT lower(username) FROM users WHERE id = $1::uuid", userID).Scan(&current); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if current != nil && *current == strings.ToLower(username) {
		return true, nil
	}
	var count int
	if err := s.db.QueryRow(ctx, "SELECT count(*) FROM users WHERE lower(username) = lower($1)", username).Scan(&count); err != nil {
		return false, err
	}
	return count == 0, nil
}

func (s *Server) checkUsername(r *http.Request) (result, error) {
	q := r.URL.Query()
	if !q.Has("username") {
		return result{}, apiErr(http.StatusBadRequest, "VALIDATION_FAILED", "Required request parameter 'username' is not present")
	}
	username := q.Get("username")
	u, err := s.currentUserOrAPIToken(r, scopeProfileRead)
	if err != nil {
		return result{}, err
	}
	var msg string
	switch {
	case !usernamePattern.MatchString(username):
		msg = "Username must contain only lowercase characters"
	case len([]rune(username)) > usernameMaxLength:
		msg = "Username cannot exceed 12 characters"
	}
	if msg != "" {
		return result{}, validationFailed(map[string]string{"username": msg})
	}
	if reservedUsernames[strings.ToLower(username)] {
		return result{}, apiErr(http.StatusForbidden, "USERNAME_NOT_ALLOWED", "This username is not allowed")
	}
	available, err := s.usernameAvailableForUser(r.Context(), u.ID, username)
	if err != nil {
		return result{}, err
	}
	return ok(map[string]bool{"isAvailable": available}), nil
}

// ---- public profiles (hot reads cached in-process, evicted on any write) ----

type publicProfileDTO struct {
	ID         string  `json:"id"`
	Username   string  `json:"username"`
	FirstName  *string `json:"firstName"`
	LastName   *string `json:"lastName"`
	PictureURL *string `json:"pictureUrl"`
	IsPublic   bool    `json:"isPublic"`
}

func (s *Server) evictPublicProfiles() {
	s.cacheGen.Add(1)
	s.publicCache.clear()
}

// cachedJSON returns cached encoded JSON or loads, encodes and caches it.
func (s *Server) cachedJSON(key string, load func() (any, error)) (result, error) {
	if v, found := s.publicCache.get(key); found {
		return result{status: http.StatusOK, raw: v.([]byte)}, nil
	}
	gen := s.cacheGen.Load()
	value, err := load()
	if err != nil {
		return result{}, err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return result{}, err
	}
	if s.cacheGen.Load() == gen {
		s.publicCache.set(key, data, s.cfg.PublicProfileCacheTTL)
	}
	return result{status: http.StatusOK, raw: data}, nil
}

func (s *Server) findPublicProfile(ctx context.Context, username string) (*publicProfileDTO, error) {
	var p publicProfileDTO
	var userPublic, profilePublic bool
	err := s.db.QueryRow(ctx, `
		SELECT u.id::text, COALESCE(pp.username, u.username), u.first_name, u.last_name, u.picture_url,
		       u.is_public, COALESCE(pp.is_public, u.is_public)
		FROM users u LEFT JOIN public_profiles pp ON pp.user_id = u.id
		WHERE lower(u.username) = lower($1) OR lower(pp.username) = lower($1)
		LIMIT 1`, username).Scan(&p.ID, &p.Username, &p.FirstName, &p.LastName, &p.PictureURL, &userPublic, &profilePublic)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apiErr(http.StatusNotFound, "PUBLIC_PROFILE_NOT_FOUND", "User does not exist")
	}
	if err != nil {
		return nil, err
	}
	p.IsPublic = userPublic && profilePublic
	if !p.IsPublic {
		return nil, apiErr(http.StatusForbidden, "PUBLIC_PROFILE_PRIVATE", "This user's profile is private")
	}
	return &p, nil
}

func (s *Server) publicProfile(r *http.Request) (result, error) {
	username := r.PathValue("username")
	return s.cachedJSON("profile:"+strings.ToLower(username), func() (any, error) {
		return s.findPublicProfile(r.Context(), username)
	})
}

func (s *Server) publicBookmarks(r *http.Request) (result, error) {
	username := r.PathValue("username")
	category := r.URL.Query().Get("category")
	return s.cachedJSON("bookmarks:"+strings.ToLower(username)+":"+strings.ToLower(category), func() (any, error) {
		p, err := s.findPublicProfile(r.Context(), username)
		if err != nil {
			return nil, err
		}
		return s.listBookmarksFor(r.Context(), p.ID, category)
	})
}

func (s *Server) publicCategories(r *http.Request) (result, error) {
	username := r.PathValue("username")
	return s.cachedJSON("categories:"+strings.ToLower(username), func() (any, error) {
		p, err := s.findPublicProfile(r.Context(), username)
		if err != nil {
			return nil, err
		}
		return s.listCategoriesFor(r.Context(), p.ID)
	})
}
