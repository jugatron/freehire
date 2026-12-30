package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	xrate "golang.org/x/time/rate"
)

func TestOnlineMatchRanksAcrossPartitionsAndFiltersBeforePaging(t *testing.T) {
	const total = 9600
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/jobs/facets" {
			fmt.Fprint(w, `{"data":{"facets":{"category":{"backend":4800,"other":4800}}}}`)
			return
		}
		query := r.URL.Query()
		if query.Has("min_skill_match") || query.Has("skills") || query.Get("work_mode") != "remote" {
			t.Errorf("altered filters: %v", query)
		}
		size, start := total, 0
		if query.Get("category") == "backend" {
			size = total / 2
		} else if query.Get("category_exclude") == "backend" {
			size, start = total/2, total/2
		}
		offset, _ := strconv.Atoi(query.Get("offset"))
		rows := make([]map[string]any, 0, 100)
		for i := start + offset; i < start+min(offset+100, size); i++ {
			skills := []string{"other"}
			if i == 0 || i == 1 {
				skills = []string{"go", "other"}
			}
			if i == total-1 {
				skills = []string{"go", "rust", "sql", "linux"}
			}
			if i == total-2 {
				skills = []string{"go"}
			}
			rows = append(rows, map[string]any{"public_slug": fmt.Sprint(i), "skills": skills})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": rows, "meta": map[string]int{"total": size}})
	}))
	defer upstream.Close()
	catalog := &onlineCatalog{
		origin: upstream.URL, client: upstream.Client(), ranking: newCatalogRanking(),
		profileSkills: func(*fiber.Ctx) ([]string, error) { return []string{"go", "rust", "sql", "linux"}, nil },
	}
	catalog.ranking.rate = xrate.NewLimiter(xrate.Inf, 1)
	app := fiber.New()
	app.Get(catalogSearchPath, catalog.Handle)
	search := func(extra string) (slugs []string, meta struct {
		Total    int                  `json:"total"`
		Progress catalogMatchProgress `json:"catalog_match"`
	}) {
		t.Helper()
		req := httptest.NewRequest("GET", catalogSearchPath+"?work_mode=remote&limit=2"+extra, nil)
		response, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var page struct {
			Meta json.RawMessage    `json:"meta"`
			Data []catalogCandidate `json:"data"`
		}
		if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(page.Meta, &meta); err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Data {
			slugs = append(slugs, row.Slug)
		}
		return slugs, meta
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		slugs, meta := search("&sort=match")
		if meta.Progress.State == "ready" {
			if meta.Total != total || strings.Join(slugs, ",") != "9599,9598" {
				t.Fatalf("full ranking = %v, meta = %+v", slugs, meta)
			}
			break
		}
		if meta.Progress.State != "scanning" || time.Now().After(deadline) {
			t.Fatalf("scan did not complete: %+v", meta)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if slugs, meta := search("&sort=match&offset=1500"); len(slugs) != 2 || meta.Total != total {
		t.Fatalf("deep pagination = %v, meta = %+v", slugs, meta)
	}
	if slugs, meta := search("&min_skill_match=80"); len(slugs) != 2 || meta.Total != 2 {
		t.Fatalf("minimum filter without match sort = %v, meta = %+v", slugs, meta)
	}
}
