package handler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
	xrate "golang.org/x/time/rate"
)

const (
	catalogRankLimit  = 100_000
	catalogBatchSize  = 100
	catalogShardSize  = 9_500
	catalogSearchPath = "/api/v1/jobs/search"
)

type catalogRanking struct {
	mu     sync.Mutex
	scans  map[string]*catalogScan
	rate   *xrate.Limiter
	worker sync.Mutex
}

type catalogScan struct {
	rows     []catalogCandidate
	meta     map[string]json.RawMessage
	expected int
	state    string
	updated  time.Time
}

type catalogCandidate struct {
	raw       json.RawMessage
	Slug      string     `json:"public_slug"`
	Skills    []string   `json:"skills"`
	PostedAt  *time.Time `json:"posted_at"`
	CreatedAt time.Time  `json:"created_at"`
	Views     int64      `json:"view_count"`
	Salary    *struct {
		Min float64 `json:"min"`
		Max float64 `json:"max"`
	} `json:"salary"`
}

type catalogMatchProgress struct {
	State    string `json:"state"`
	Scanned  int    `json:"scanned"`
	Expected int    `json:"expected"`
}

func newCatalogRanking() *catalogRanking {
	return &catalogRanking{
		scans: make(map[string]*catalogScan),
		rate:  xrate.NewLimiter(xrate.Every(550*time.Millisecond), 1),
	}
}

// Use a shared snapshot per set of public filters. Profile data is read and
// scored locally, so changing the minimum or the profile never re-crawls.
func (h *onlineCatalog) matchSearch(c *fiber.Ctx, skills []string) error {
	limit, offset, err := pageParamsWithin(c, 20, catalogBatchSize, catalogRankLimit)
	if err != nil {
		return err
	}
	query, err := url.ParseQuery(string(c.Request().URI().QueryString()))
	if err != nil {
		return fiber.NewError(http.StatusBadRequest, "Invalid search query")
	}
	sortBy := query.Get("sort")
	ascending := query.Get("order") == "asc"
	minimum, _ := strconv.Atoi(strings.TrimSpace(query.Get(minSkillMatchParam)))
	if minimum < 1 || minimum > 100 {
		minimum = 0
		if sortBy != sortMatch {
			return h.serve(c, true, "")
		}
	}
	relevance := sortBy == "" && query.Get("q") != ""
	for _, name := range []string{"limit", "offset", "sort", "order", minSkillMatchParam} {
		query.Del(name)
	}
	if !relevance {
		query.Set("sort", "posted_at")
		query.Set("order", "desc")
	}
	snapshot := h.ranking.scan(h, query, relevance)
	ranked := rankCatalogCandidates(snapshot.rows, skills, sortBy, ascending, relevance, minimum)
	data := make([]json.RawMessage, 0, limit)
	if snapshot.state == "ready" || offset == 0 {
		for _, row := range ranked[min(offset, len(ranked)):min(offset+limit, len(ranked))] {
			data = append(data, row.raw)
		}
	}
	meta := make(map[string]json.RawMessage, len(snapshot.meta)+5)
	for k, v := range snapshot.meta {
		meta[k] = v
	}
	delete(meta, "total_is_lower_bound")
	if snapshot.state == "scanning" {
		meta["total_is_lower_bound"] = json.RawMessage("true")
	}
	meta["total"] = json.RawMessage(strconv.Itoa(len(ranked)))
	meta["offset"] = json.RawMessage(strconv.Itoa(offset))
	meta["limit"] = json.RawMessage(strconv.Itoa(limit))
	meta["catalog_match"], _ = json.Marshal(catalogMatchProgress{
		State: snapshot.state, Scanned: len(snapshot.rows), Expected: snapshot.expected,
	})
	c.Set("Cache-Control", "private, no-store")
	c.Set("X-Catalog-Source", "freehire.me")
	return c.JSON(struct {
		Data []json.RawMessage          `json:"data"`
		Meta map[string]json.RawMessage `json:"meta"`
	}{data, meta})
}

type scoredCatalogCandidate struct {
	*catalogCandidate
	percent, matched int
}

func rankCatalogCandidates(rows []catalogCandidate, skills []string, sortBy string, ascending, relevance bool, minimum int) []scoredCatalogCandidate {
	held := make(map[string]bool, len(skills))
	for _, skill := range skills {
		held[strings.ToLower(skill)] = true
	}
	ranked := make([]scoredCatalogCandidate, 0, len(rows))
	for i := range rows {
		row := scoredCatalogCandidate{catalogCandidate: &rows[i]}
		for _, skill := range row.Skills {
			if held[strings.ToLower(skill)] {
				row.matched++
			}
		}
		if len(row.Skills) > 0 {
			row.percent = int(math.Round(float64(row.matched) / float64(len(row.Skills)) * 100))
		}
		if row.percent >= minimum {
			ranked = append(ranked, row)
		}
	}
	if !relevance {
		slices.SortFunc(ranked, func(a, b scoredCatalogCandidate) int {
			if sortBy == sortMatch {
				if order := cmp.Or(cmp.Compare(b.percent, a.percent), cmp.Compare(b.matched, a.matched)); order != 0 {
					return order
				}
			}
			order := compareCatalogOrder(a.catalogCandidate, b.catalogCandidate, sortBy)
			if ascending && sortBy != sortMatch {
				order = -order
			}
			return cmp.Or(order, strings.Compare(a.Slug, b.Slug))
		})
	}
	return ranked
}

func compareCatalogOrder(a, b *catalogCandidate, sortBy string) int {
	switch sortBy {
	case "created_at":
		return b.CreatedAt.Compare(a.CreatedAt)
	case "view_count":
		return cmp.Compare(b.Views, a.Views)
	case "salary_min", "salary_max":
		if a.Salary == nil || b.Salary == nil {
			switch {
			case a.Salary != nil:
				return -1
			case b.Salary != nil:
				return 1
			default:
				return 0
			}
		}
		if sortBy == "salary_min" {
			return cmp.Compare(b.Salary.Min, a.Salary.Min)
		}
		return cmp.Compare(b.Salary.Max, a.Salary.Max)
	default:
		left, right := a.CreatedAt, b.CreatedAt
		if a.PostedAt != nil {
			left = *a.PostedAt
		}
		if b.PostedAt != nil {
			right = *b.PostedAt
		}
		return right.Compare(left)
	}
}

func (r *catalogRanking) scan(h *onlineCatalog, query url.Values, relevance bool) catalogScan {
	key := query.Encode()
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if s := r.scans[key]; s != nil {
		ttl := 30 * time.Minute
		if s.state == "error" {
			ttl = 10 * time.Second
		}
		if s.state == "scanning" || now.Sub(s.updated) < ttl {
			return *s
		}
		delete(r.scans, key)
	}
	if len(r.scans) >= 3 {
		var oldest string
		for k, s := range r.scans {
			if s.state != "scanning" && (oldest == "" || s.updated.Before(r.scans[oldest].updated)) {
				oldest = k
			}
		}
		if oldest == "" {
			return catalogScan{state: "busy"}
		}
		delete(r.scans, oldest)
	}
	scan := &catalogScan{state: "scanning", updated: now}
	r.scans[key] = scan
	go r.collect(h, scan, query, relevance)
	return *scan
}

var errCatalogTooBroad = errors.New("catalogue search is too broad")

func (r *catalogRanking) collect(h *onlineCatalog, scan *catalogScan, query url.Values, relevance bool) {
	r.worker.Lock()
	defer r.worker.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	seen := make(map[string]struct{})
	visit := func(rows []catalogCandidate) {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, row := range rows {
			if _, found := seen[row.Slug]; found {
				continue
			}
			seen[row.Slug] = struct{}{}
			scan.rows = append(scan.rows, row)
		}
	}
	root, err := r.readPage(ctx, h, query, 0)
	if err == nil {
		r.mu.Lock()
		scan.expected, scan.meta = root.total, root.meta
		r.mu.Unlock()
		switch {
		case root.total > catalogRankLimit || (relevance && root.total > maxPageWindow):
			err = errCatalogTooBroad
		default:
			err = r.walk(ctx, h, query, root, visit)
		}
	}
	state := "ready"
	switch {
	case errors.Is(err, errCatalogTooBroad):
		state = "narrow"
	case err != nil:
		state = "error"
		slog.Warn("online catalogue match scan failed", "error", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	scan.state, scan.updated = state, time.Now()
	if state == "narrow" {
		scan.rows = nil
	}
}

type catalogScanPage struct {
	rows  []catalogCandidate
	meta  map[string]json.RawMessage
	total int
}

func (r *catalogRanking) readPage(ctx context.Context, h *onlineCatalog, query url.Values, offset int) (catalogScanPage, error) {
	page := copyCatalogQuery(query)
	page.Set("limit", strconv.Itoa(catalogBatchSize))
	if offset > 0 {
		page.Set("offset", strconv.Itoa(offset))
	}
	var result catalogScanPage
	var response struct {
		Data []json.RawMessage          `json:"data"`
		Meta map[string]json.RawMessage `json:"meta"`
	}
	if err := r.read(ctx, h, catalogSearchPath, page, &response); err != nil {
		return result, err
	}
	if err := json.Unmarshal(response.Meta["total"], &result.total); err != nil || result.total < 0 {
		return result, errors.New("invalid catalogue search total")
	}
	result.meta = response.Meta
	result.rows = make([]catalogCandidate, 0, len(response.Data))
	for _, raw := range response.Data {
		var candidate catalogCandidate
		if err := json.Unmarshal(raw, &candidate); err != nil || candidate.Slug == "" {
			return result, errors.New("invalid catalogue posting")
		}
		candidate.raw = raw
		result.rows = append(result.rows, candidate)
	}
	return result, nil
}

func (r *catalogRanking) read(ctx context.Context, h *onlineCatalog, path string, query url.Values, dst any) error {
	for attempt := 0; ; attempt++ {
		if err := r.rate.Wait(ctx); err != nil {
			return err
		}
		body, status, headers, err := h.fetch(ctx, path, query.Encode())
		if err == nil && status == http.StatusOK {
			return json.Unmarshal(body, dst)
		}
		if attempt >= 4 || (err == nil && status < 500 && status != http.StatusTooManyRequests) {
			return fmt.Errorf("catalogue %s (%d): %v", path, status, err)
		}
		backoff := time.Duration(1<<attempt) * time.Second
		if seconds, _ := strconv.Atoi(headers.Get("Retry-After")); seconds > 0 {
			backoff = time.Duration(seconds) * time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}
}

func (r *catalogRanking) walk(ctx context.Context, h *onlineCatalog, query url.Values, first catalogScanPage, visit func([]catalogCandidate)) error {
	visit(first.rows)
	if first.total > catalogShardSize && query.Get("sort") != "" {
		left, right, err := r.split(ctx, h, query, first.total)
		if err != nil {
			return err
		}
		for _, child := range []url.Values{left, right} {
			page, err := r.readPage(ctx, h, child, 0)
			if err != nil {
				return err
			}
			if err := r.walk(ctx, h, child, page, visit); err != nil {
				return err
			}
		}
		return nil
	}
	for offset, page := catalogBatchSize, first; len(page.rows) == catalogBatchSize && offset < page.total; offset += catalogBatchSize {
		if offset+catalogBatchSize > maxPageWindow {
			return errors.New("catalogue partition grew beyond its pagination window")
		}
		next, err := r.readPage(ctx, h, query, offset)
		if err != nil {
			return err
		}
		visit(next.rows)
		page = next
	}
	return nil
}

func (r *catalogRanking) split(ctx context.Context, h *onlineCatalog, query url.Values, total int) (url.Values, url.Values, error) {
	facetQuery := copyCatalogQuery(query)
	facetQuery.Del("sort")
	facetQuery.Del("order")
	var out struct {
		Data struct {
			Facets map[string]map[string]int `json:"facets"`
		} `json:"data"`
	}
	if err := r.read(ctx, h, "/api/v1/jobs/facets", facetQuery, &out); err != nil {
		return nil, nil, err
	}
	// These are scalar posting attributes. A group "has one of these" and
	// its complement include every posting, including missing facet values.
	for _, field := range []string{"category", "source", "work_mode", "source_type", "posting_language", "seniority"} {
		if query.Has(field) || query.Has(field+"_mode") || (field == "work_mode" && query.Has("work_mode_remote_anywhere")) {
			continue
		}
		excluded := make(map[string]bool)
		for _, values := range query[field+"_exclude"] {
			for _, value := range strings.Split(values, ",") {
				excluded[value] = true
			}
		}
		type bucket struct {
			value string
			count int
		}
		var buckets []bucket
		for value, count := range out.Data.Facets[field] {
			if !excluded[value] && count > 0 && count < total && !strings.Contains(value, ",") {
				buckets = append(buckets, bucket{value, count})
			}
		}
		slices.SortFunc(buckets, func(a, b bucket) int {
			return cmp.Or(cmp.Compare(b.count, a.count), strings.Compare(a.value, b.value))
		})
		var group []string
		sum := 0
		for _, b := range buckets {
			if len(group) == 20 || (sum != 0 && sum+b.count > total/2) {
				break
			}
			group = append(group, b.value)
			sum += b.count
		}
		if sum < total/20 || sum > total-total/20 || len(excluded)+len(group) > 90 {
			continue
		}
		left, right := copyCatalogQuery(query), copyCatalogQuery(query)
		left.Set(field, strings.Join(group, ","))
		combined := slices.Clone(group)
		for v := range excluded {
			combined = append(combined, v)
		}
		slices.Sort(combined)
		right.Set(field+"_exclude", strings.Join(combined, ","))
		return left, right, nil
	}
	return nil, nil, errCatalogTooBroad
}

func copyCatalogQuery(query url.Values) url.Values {
	copy := make(url.Values, len(query))
	for key, values := range query {
		copy[key] = slices.Clone(values)
	}
	return copy
}
