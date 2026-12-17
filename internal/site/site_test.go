package site_test

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"hnamcms/internal/content"
	"hnamcms/internal/site"
)

func TestPublishingAcrossConnectionsAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "cms with spaces.db")
	reader, err := content.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	writer, err := content.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })

	const (
		slug  = "bai-viet-dau-tien"
		title = "Bài viết đầu tiên"
		body  = "Dòng đầu & dòng tiếp theo."
	)
	if err := writer.CreateDraft(ctx, slug, title, body); err != nil {
		t.Fatal(err)
	}
	if err := writer.CreateDraft(ctx, slug, "Cập nhật ngoài ý muốn", body); !errors.Is(err, content.ErrDuplicate) {
		t.Fatalf("duplicate draft error = %v", err)
	}
	if err := writer.Publish(ctx, "chua-ton-tai"); !errors.Is(err, content.ErrNotFound) {
		t.Fatalf("unknown article error = %v", err)
	}

	handler := site.New(reader)
	if response := get(handler, "/"); response.Code != http.StatusOK || strings.Contains(response.Body.String(), title) {
		t.Fatalf("draft appeared in index or index failed: %d %s", response.Code, response.Body.String())
	}
	articlePath := "/articles/" + slug
	if response := get(handler, articlePath); response.Code != http.StatusNotFound || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("draft response = %d, cache = %q", response.Code, response.Header().Get("Cache-Control"))
	}
	if err := writer.Publish(ctx, slug); err != nil {
		t.Fatal(err)
	}
	if response := get(handler, "/"); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), articlePath) {
		t.Fatalf("published article missing from index: %d %s", response.Code, response.Body.String())
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := content.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	response := get(site.New(restarted), articlePath)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), title) || !strings.Contains(response.Body.String(), "Dòng đầu &amp; dòng tiếp theo.") {
		t.Fatalf("article missing or incorrectly rendered after reopening: %d %s", response.Code, response.Body.String())
	}
}

// TestIndexOrdersEqualTimestampsByAscendingSlug pins the public index order
// when several articles share a publishing timestamp: tied rows render in
// ascending slug order, regardless of insertion or publishing order, and
// draft rows never appear.
func TestIndexOrdersEqualTimestampsByAscendingSlug(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "cms.db")
	store, err := content.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	// Insert and publish in reverse slug order so the expected rendering
	// cannot be explained by insertion order.
	tied := []struct {
		slug, title string
	}{
		{"gamma-post", "Gamma post"},
		{"beta-post", "Beta post"},
		{"alpha-post", "Alpha post"},
	}
	for _, article := range tied {
		if err := store.CreateDraft(ctx, article.slug, article.title, "Nội dung."); err != nil {
			t.Fatal(err)
		}
		if err := store.Publish(ctx, article.slug); err != nil {
			t.Fatal(err)
		}
	}
	// A draft whose slug sorts before every tied row must stay off the index.
	const (
		draftSlug  = "aaa-draft"
		draftTitle = "Draft that must not render"
	)
	if err := store.CreateDraft(ctx, draftSlug, draftTitle, "Nội dung nháp."); err != nil {
		t.Fatal(err)
	}

	// Publish sets published_at from the current time with one-second
	// resolution, so force the three rows to an identical timestamp to
	// make the tie deterministic.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	result, err := raw.ExecContext(ctx,
		"UPDATE articles SET published_at = ? WHERE slug IN (?, ?, ?)",
		int64(1700000000), "alpha-post", "beta-post", "gamma-post")
	if err != nil {
		t.Fatal(err)
	}
	if updated, err := result.RowsAffected(); err != nil || updated != 3 {
		t.Fatalf("tied rows updated = %d, err = %v, want 3", updated, err)
	}

	response := get(site.New(store), "/")
	if response.Code != http.StatusOK {
		t.Fatalf("index status = %d, body = %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	alpha := strings.Index(body, "/articles/alpha-post")
	beta := strings.Index(body, "/articles/beta-post")
	gamma := strings.Index(body, "/articles/gamma-post")
	if alpha < 0 || beta < 0 || gamma < 0 {
		t.Fatalf("published article missing from index: %s", body)
	}
	if !(alpha < beta && beta < gamma) {
		t.Fatalf("tied articles not in ascending slug order (alpha=%d beta=%d gamma=%d): %s", alpha, beta, gamma, body)
	}
	if strings.Contains(body, draftSlug) || strings.Contains(body, draftTitle) {
		t.Fatalf("draft appeared in index: %s", body)
	}
}

func get(handler http.Handler, path string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	return response
}

// realRequest issues a request against a live httptest server so net/http
// applies HEAD semantics (empty body, GET Content-Length preserved) that
// httptest.ResponseRecorder bypasses.
func realRequest(t *testing.T, server *httptest.Server, method, path string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, body
}

func TestPublicRoutesCacheHeadersAndHEAD(t *testing.T) {
	ctx := t.Context()
	store, err := content.Open(ctx, filepath.Join(t.TempDir(), "cms.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	const (
		publishedSlug  = "bai-viet-da-xuat-ban"
		publishedTitle = "Bài viết đã xuất bản"
		draftSlug      = "bai-viet-nhap"
	)
	if err := store.CreateDraft(ctx, publishedSlug, publishedTitle, "Nội dung đã xuất bản."); err != nil {
		t.Fatal(err)
	}
	if err := store.Publish(ctx, publishedSlug); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateDraft(ctx, draftSlug, "Bài viết nháp", "Nội dung nháp."); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(site.New(store))
	defer server.Close()

	const (
		htmlContentType = "text/html; charset=utf-8"
		cacheNoCache    = "no-cache"
		cacheNoStore    = "no-store"
		nosniff         = "nosniff"
	)

	for _, route := range []struct {
		name string
		path string
	}{
		{name: "index", path: "/"},
		{name: "published details", path: "/articles/" + publishedSlug},
	} {
		t.Run(route.name+" "+http.MethodGet, func(t *testing.T) {
			response, body := realRequest(t, server, http.MethodGet, route.path)
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, body = %s", response.StatusCode, body)
			}
			if got := response.Header.Get("Cache-Control"); got != cacheNoCache {
				t.Fatalf("Cache-Control = %q, want %q", got, cacheNoCache)
			}
			if got := response.Header.Get("Content-Type"); got != htmlContentType {
				t.Fatalf("Content-Type = %q, want %q", got, htmlContentType)
			}
			if got := response.Header.Get("X-Content-Type-Options"); got != nosniff {
				t.Fatalf("X-Content-Type-Options = %q, want %q", got, nosniff)
			}
			if len(body) == 0 {
				t.Fatal("GET response body is empty")
			}
		})
		t.Run(route.name+" "+http.MethodHead, func(t *testing.T) {
			getResponse, getBody := realRequest(t, server, http.MethodGet, route.path)
			if getResponse.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, body = %s", getResponse.StatusCode, getBody)
			}
			if got := getResponse.Header.Get("Cache-Control"); got != cacheNoCache {
				t.Fatalf("Cache-Control = %q, want %q", got, cacheNoCache)
			}
			if got := getResponse.Header.Get("Content-Type"); got != htmlContentType {
				t.Fatalf("Content-Type = %q, want %q", got, htmlContentType)
			}
			if got := getResponse.Header.Get("X-Content-Type-Options"); got != nosniff {
				t.Fatalf("X-Content-Type-Options = %q, want %q", got, nosniff)
			}
			if len(getBody) == 0 {
				t.Fatal("GET response body is empty")
			}
			getContentLength := getResponse.ContentLength

			headResponse, headBody := realRequest(t, server, http.MethodHead, route.path)
			if headResponse.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, body = %s", headResponse.StatusCode, headBody)
			}
			if got := headResponse.Header.Get("Cache-Control"); got != cacheNoCache {
				t.Fatalf("Cache-Control = %q, want %q", got, cacheNoCache)
			}
			if got := headResponse.Header.Get("Content-Type"); got != htmlContentType {
				t.Fatalf("Content-Type = %q, want %q", got, htmlContentType)
			}
			if got := headResponse.Header.Get("X-Content-Type-Options"); got != nosniff {
				t.Fatalf("X-Content-Type-Options = %q, want %q", got, nosniff)
			}
			if len(headBody) != 0 {
				t.Fatalf("HEAD response body = %q, want empty", headBody)
			}
			if headResponse.ContentLength != getContentLength {
				t.Fatalf("HEAD Content-Length = %d, want GET Content-Length %d", headResponse.ContentLength, getContentLength)
			}
		})
	}

	var getContentLength int64
	t.Run("draft details "+http.MethodGet, func(t *testing.T) {
		response, body := realRequest(t, server, http.MethodGet, "/articles/"+draftSlug)
		if response.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusNotFound)
		}
		if got := response.Header.Get("Cache-Control"); got != cacheNoStore {
			t.Fatalf("Cache-Control = %q, want %q", got, cacheNoStore)
		}
		if len(body) == 0 {
			t.Fatal("GET response body is empty")
		}
		getContentLength = response.ContentLength
	})
	t.Run("draft details "+http.MethodHead, func(t *testing.T) {
		response, body := realRequest(t, server, http.MethodHead, "/articles/"+draftSlug)
		if response.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusNotFound)
		}
		if got := response.Header.Get("Cache-Control"); got != cacheNoStore {
			t.Fatalf("Cache-Control = %q, want %q", got, cacheNoStore)
		}
		if len(body) != 0 {
			t.Fatalf("HEAD response body = %q, want empty", body)
		}
		if response.ContentLength != getContentLength {
			t.Fatalf("HEAD Content-Length = %d, want GET Content-Length %d", response.ContentLength, getContentLength)
		}
	})
}

// Go’s GET route patterns intentionally allow HEAD but reject write methods.
func TestPublicRoutesRejectMutatingMethods(t *testing.T) {
	ctx := t.Context()
	store, err := content.Open(ctx, filepath.Join(t.TempDir(), "cms.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	const slug = "public-methods"
	if err := store.CreateDraft(ctx, slug, "A published article", "Original article body."); err != nil {
		t.Fatal(err)
	}
	if err := store.Publish(ctx, slug); err != nil {
		t.Fatal(err)
	}
	before, err := store.GetHistory(ctx, slug)
	if err != nil {
		t.Fatal(err)
	}
	draftsBefore, err := store.ListDrafts(ctx, "", "", 1)
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(site.New(store))
	t.Cleanup(server.Close)
	for _, path := range []string{"/", "/articles/" + slug} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			t.Run(method+" "+path, func(t *testing.T) {
				response, body := realRequest(t, server, method, path)
				if response.StatusCode != http.StatusMethodNotAllowed {
					t.Fatalf("status = %d, want 405; body = %s", response.StatusCode, body)
				}
				allow := strings.Split(response.Header.Get("Allow"), ",")
				methods := make(map[string]bool, len(allow))
				for _, allowed := range allow {
					methods[strings.TrimSpace(allowed)] = true
				}
				if len(methods) != 2 || !methods[http.MethodGet] || !methods[http.MethodHead] {
					t.Fatalf("Allow = %q, want only GET and HEAD", response.Header.Get("Allow"))
				}
			})
		}
	}

	after, err := store.GetHistory(ctx, slug)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatal("rejected requests changed the article history")
	}
	draftsAfter, err := store.ListDrafts(ctx, "", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(draftsAfter, draftsBefore) {
		t.Fatal("rejected requests changed the article listing")
	}
}
