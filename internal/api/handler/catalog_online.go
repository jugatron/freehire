package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/strelov1/freehire/internal/identity/auth"
	"github.com/strelov1/freehire/internal/identity/userprofile"

	"github.com/strelov1/freehire/internal/job/job"
	"github.com/strelov1/freehire/internal/job/jobderive"
	"github.com/strelov1/freehire/internal/job/jobview"
	"github.com/strelov1/freehire/internal/platform/cache"
	"github.com/strelov1/freehire/internal/platform/db"
	"github.com/strelov1/freehire/internal/platform/pgconv"
)

const catalogResponseLimit = 4 << 20

// onlineCatalog reads only public catalogue data. Account credentials and personal
// endpoints never cross the upstream boundary. Full postings are mirrored on demand
// so the existing local tracker, matching and CV tools keep using local job ids.
type onlineCatalog struct {
	ranking       *catalogRanking
	origin        string
	client        *http.Client
	cache         cache.Cache
	mirror        func(context.Context, jobview.Job) error
	profileSkills func(*fiber.Ctx) ([]string, error)
}

func newOnlineCatalog(pool *pgxpool.Pool, c cache.Cache, profiles profileReader) *onlineCatalog {
	return &onlineCatalog{
		origin: "https://freehire.me", ranking: newCatalogRanking(),
		client: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		cache:  c,
		mirror: func(ctx context.Context, view jobview.Job) error { return mirrorCatalogJob(ctx, pool, view) },
		profileSkills: func(c *fiber.Ctx) ([]string, error) {
			userID, ok := auth.UserID(c)
			if !ok || profiles == nil {
				return nil, nil
			}
			profile, err := profiles.Get(c.UserContext(), userID)
			if errors.Is(err, userprofile.ErrNotFound) {
				return nil, nil
			}
			return profile.Skills, err
		},
	}
}

// catalogRoute returns a public read or a job identity needed by a local action.
// Everything else, especially /auth, /me and writes, stays on the local API.
func catalogRoute(method, path string) (public bool, slug string) {
	path = strings.TrimPrefix(path, "/api/v1")
	if method == http.MethodGet {
		switch path {
		case "/jobs", "/jobs/search", "/jobs/facets", "/agent/jobs/search", "/companies", "/companies/subindustries", "/geo/cities", "/stats/catalog", "/stats/facets", "/sources", "/suggest":
			return true, ""
		}
		if parts := strings.Split(strings.Trim(path, "/"), "/"); len(parts) == 2 && parts[0] == "companies" {
			return true, ""
		}
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 2 || parts[0] != "jobs" || !strings.Contains(parts[1], "-") {
		return false, ""
	}
	if method == http.MethodGet && len(parts) == 3 {
		switch parts[2] {
		case "copies", "similar", "apply-form":
			return true, ""
		}
	}
	if len(parts) == 2 && method == http.MethodGet {
		return false, parts[1]
	}
	if len(parts) >= 3 {
		switch parts[2] {
		case "view", "apply", "save", "dismiss", "track", "stage", "vote", "match", "match-analysis", "fit":
			return false, parts[1]
		}
	}
	return false, ""
}

func (h *onlineCatalog) register(api fiber.Router, mw middleware) {
	api.Use(func(c *fiber.Ctx) error {
		if c.Method() == http.MethodGet && c.Path() == catalogSearchPath && (c.Query("sort") == sortMatch || c.Query(minSkillMatchParam) != "") && mw.optional != nil {
			return mw.optional(c)
		}
		return c.Next()
	}, h.Handle)
}

func (h *onlineCatalog) Handle(c *fiber.Ctx) error {
	public, slug := catalogRoute(c.Method(), c.Path())
	if !public && slug == "" {
		return c.Next()
	}
	if public && c.Path() == catalogSearchPath && (c.Query("sort") == sortMatch || c.Query(minSkillMatchParam) != "") && h.profileSkills != nil {
		skills, err := h.profileSkills(c)
		if err != nil {
			return fiber.NewError(fiber.StatusServiceUnavailable, "Cannot load your skills profile")
		}
		if len(skills) > 0 {
			return h.matchSearch(c, skills)
		}
	}
	return h.serve(c, public, slug)
}

func (h *onlineCatalog) serve(c *fiber.Ctx, public bool, slug string) error {
	path := c.Path()
	query := string(c.Request().URI().QueryString())
	if slug != "" {
		path = "/api/v1/jobs/" + slug
		query = ""
	}
	body, status, headers, err := h.fetch(c.UserContext(), path, query)
	if err != nil {
		return fiber.NewError(fiber.StatusBadGateway, "Online catalogue is unavailable; please retry shortly")
	}
	c.Set("X-Catalog-Source", "freehire.me")
	for _, name := range []string{"Retry-After", "X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		if value := headers.Get(name); value != "" {
			c.Set(name, value)
		}
	}
	if slug != "" {
		// Private and locally added postings do not exist upstream. Their normal
		// local handlers still decide visibility and authorisation.
		if status == http.StatusNotFound {
			return c.Next()
		}
		if status != http.StatusOK {
			return c.Status(status).Type("json").Send(body)
		}
		var envelope struct {
			Data jobview.Job `json:"data"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil || envelope.Data.PublicSlug == "" {
			return fiber.NewError(fiber.StatusBadGateway, "Invalid online posting response")
		}
		if err := h.mirror(c.UserContext(), envelope.Data); err != nil {
			return err
		}
		// Preserve the local view's votes, saved state and authenticated overlays.
		return c.Next()
	}
	return c.Status(status).Type("json").Send(body)
}

func (h *onlineCatalog) fetch(ctx context.Context, path, query string) ([]byte, int, http.Header, error) {
	uri := h.origin + path
	if query != "" {
		uri += "?" + query
	}
	key := fmt.Sprintf("online-catalog:v1:%x", sha256.Sum256([]byte(uri)))
	if h.cache != nil {
		if body, ok, _ := h.cache.Get(ctx, key); ok {
			return body, http.StatusOK, http.Header{}, nil
		}
	}
	// Construct a new request rather than cloning the caller's: no cookies,
	// Authorization, IP overrides or personal headers may reach the public host.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "freehire-personal-online-catalog/1.0")
	res, err := h.client.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, catalogResponseLimit+1))
	if err != nil {
		return nil, 0, nil, fmt.Errorf("read catalogue response: %w", err)
	}
	if len(body) > catalogResponseLimit {
		return nil, 0, nil, fmt.Errorf("catalogue response too large")
	}
	if !json.Valid(body) {
		return nil, res.StatusCode, res.Header, fmt.Errorf("catalogue response is not JSON")
	}
	if res.StatusCode == http.StatusOK && h.cache != nil {
		_ = h.cache.Set(ctx, key, body, time.Minute)
	}
	return body, res.StatusCode, res.Header, nil
}

func mirrorCatalogJob(ctx context.Context, pool *pgxpool.Pool, view jobview.Job) error {
	destination := view.URL
	if destination == "" {
		// The public catalogue supplies a first-party redirect for external jobs.
		// Keep it as a destination without following it from the local API.
		if u, err := url.Parse(view.ApplyURL); err == nil && u.Scheme == "https" &&
			u.Host == "freehire.me" && u.User == nil && u.Path == "/api/v1/go/"+view.PublicSlug {
			destination = view.ApplyURL
		}
	}
	draft := job.Draft{
		Input: jobderive.Input{
			Source: view.Source, ExternalID: view.ExternalID, Title: view.Title,
			Company: view.Company, Location: view.Location, Description: view.Description,
			WorkMode: view.WorkMode, Countries: view.Countries, Regions: view.Regions,
			Cities: view.Cities, Skills: view.Skills,
		},
		URL: destination, Remote: view.WorkMode == "remote", PostedAt: catalogTime(view.PostedAt),
		CanonicalCompanySlug: view.CompanySlug,
	}
	aggregate, err := job.New(draft)
	if err != nil {
		return fiber.NewError(fiber.StatusBadGateway, "Online posting has no valid identity")
	}
	params := aggregate.Fields().UpsertParams()
	// Import the identity already minted by the publisher, including slugs minted
	// before a title change. Never invent a new public identity for an existing job.
	params.PublicSlug = view.PublicSlug
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	queries := db.New(tx)
	stored, err := queries.UpsertJob(ctx, params)
	if err != nil {
		return err
	}
	enrichment, err := json.Marshal(view.Enrichment)
	if err != nil {
		return err
	}
	if err := queries.SetJobEnrichment(ctx, db.SetJobEnrichmentParams{
		ID: stored.ID, Enrichment: enrichment, EnrichedAt: pgconv.Timestamptz(catalogTime(view.EnrichedAt)), EnrichmentVersion: view.EnrichmentVersion,
	}); err != nil {
		return err
	}
	if view.ClosedAt != nil {
		if _, err := queries.CloseJobBySourceExternalID(ctx, db.CloseJobBySourceExternalIDParams{Source: view.Source, ExternalID: view.ExternalID}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func catalogTime(value *string) *time.Time {
	if value == nil {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, *value)
	if err != nil {
		return nil
	}
	return &parsed
}
