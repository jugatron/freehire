package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/strelov1/freehire/internal/job/jobview"
	"github.com/strelov1/freehire/internal/platform/cache"
)

func TestCatalogRouteKeepsPersonalAndWriteEndpointsLocal(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		public       bool
		slug         string
	}{
		{"GET", "/api/v1/jobs/search", true, ""},
		{"GET", "/api/v1/jobs/facets", true, ""},
		{"GET", "/api/v1/sources", true, ""},
		{"GET", "/api/v1/status", false, ""},
		{"GET", "/api/v1/companies/acme", true, ""},
		{"GET", "/api/v1/jobs/engineer-acme-abc", false, "engineer-acme-abc"},
		{"POST", "/api/v1/jobs/engineer-acme-abc/save", false, "engineer-acme-abc"},
		{"GET", "/api/v1/me/resume", false, ""},
		{"POST", "/api/v1/auth/login", false, ""},
		{"POST", "/api/v1/jobs", false, ""},
		{"PATCH", "/api/v1/companies/acme", false, ""},
		{"GET", "/api/v1/jobs/sitemap", false, ""},
	} {
		public, slug := catalogRoute(tc.method, tc.path)
		if public != tc.public || slug != tc.slug {
			t.Errorf("%s %s: got %v, %q", tc.method, tc.path, public, slug)
		}
	}
}

func TestOnlineCatalogPublicReadsStripCredentialsAndCache(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		for _, key := range []string{"Cookie", "Authorization", "X-Real-IP", "X-Forwarded-For"} {
			if r.Header.Get(key) != "" {
				t.Errorf("leaked header %s", key)
			}
		}
		if r.URL.RawQuery != "work_mode=remote&limit=1" {
			t.Errorf("lost search filters: %s", r.URL.RawQuery)
		}
		fmt.Fprint(w, `{"data":[],"meta":{"total":222033}}`)
	}))
	defer upstream.Close()
	h := &onlineCatalog{origin: upstream.URL, client: upstream.Client(), cache: cache.NewMemory()}
	app := fiber.New()
	app.Use(h.Handle)
	app.All("/*", func(c *fiber.Ctx) error { return c.SendString("local") })
	for range 2 {
		req := httptest.NewRequest("GET", "/api/v1/jobs/search?work_mode=remote&limit=1", nil)
		req.Header.Set("Cookie", "local-session=secret")
		req.Header.Set("Authorization", "Bearer local-secret")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(body), "222033") {
			t.Fatalf("bad catalogue response: %s", body)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("cache missed: %d upstream calls", calls.Load())
	}
	res, err := app.Test(httptest.NewRequest("GET", "/api/v1/me/resume", nil))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if calls.Load() != 1 {
		t.Fatal("personal endpoint reached upstream")
	}
}

func TestOnlineCatalogMirrorsFullDetailBeforeLocalAction(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/v1/jobs/engineer-acme-abc" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"data":{"public_slug":"engineer-acme-abc","source":"test","external_id":"1","title":"Engineer","description":"Full body"}}`)
	}))
	defer upstream.Close()
	mirrored := false
	h := &onlineCatalog{origin: upstream.URL, client: upstream.Client(), mirror: func(_ context.Context, view jobview.Job) error {
		mirrored = view.Description == "Full body" && view.PublicSlug == "engineer-acme-abc"
		return nil
	}}
	app := fiber.New()
	app.Use(h.Handle)
	app.Post("/api/v1/jobs/:slug/save", func(c *fiber.Ctx) error {
		if !mirrored {
			t.Error("save ran before materialisation")
		}
		return c.SendString("saved locally")
	})
	res, err := app.Test(httptest.NewRequest("POST", "/api/v1/jobs/engineer-acme-abc/save", nil))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || !mirrored {
		t.Fatal("local save did not complete")
	}
}

func TestOnlineCatalogPreservesRateLimitsAndLocalOnlyJobs(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/jobs/local-only-abc") {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":"job not found"}`)
			return
		}
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
		fmt.Fprint(w, `{"error":"rate limited"}`)
	}))
	defer upstream.Close()
	app := fiber.New()
	h := &onlineCatalog{origin: upstream.URL, client: upstream.Client()}
	app.Use(h.Handle)
	app.Get("/api/v1/jobs/:slug", func(c *fiber.Ctx) error { return c.SendString("local posting") })
	res, err := app.Test(httptest.NewRequest("GET", "/api/v1/jobs/search", nil))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 429 || res.Header.Get("Retry-After") != "60" {
		t.Fatal("upstream refusal was hidden")
	}
	res, err = app.Test(httptest.NewRequest("GET", "/api/v1/jobs/local-only-abc", nil))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != "local posting" {
		t.Fatal("lost local-only posting")
	}
}
