// This file is part of Aguaxaca.
// Copyright (C) 2026 Arnaud Berthomier.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or (at
// your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the GNU
// General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.

package collector

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// NOTE: The fixture JSON shapes in this file are modeled from the twitterapi.io
// docs (endpoint, data.tweets[], status/msg, extendedEntities.media[].type). The
// media URL field name (media_url_https) is NOT confirmed by the docs and may
// differ in practice — the camelCase mediaUrlHttps fallback and the "no usable URL"
// warning log exist for that reason. Validate against one live response before
// relying on this in production.

// Mock TwitterAPI.io server
type testServer struct {
	srv           *httptest.Server
	apiStatus     int
	apiBody       string
	imageHits     map[string]int
	imageQuery    map[string]string
	imageHandlers map[string]http.HandlerFunc
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	ts := &testServer{
		apiStatus:     http.StatusOK,
		apiBody:       `{"status":"success","data":{"tweets":[]},"has_next_page":false,"next_cursor":""}`,
		imageHits:     map[string]int{},
		imageQuery:    map[string]string{},
		imageHandlers: map[string]http.HandlerFunc{},
	}
	ts.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/twitter/user/last_tweets":
			if r.Header.Get("X-API-Key") != "test-key" {
				t.Error("last_tweets: missing or wrong X-API-Key header")
			}
			w.WriteHeader(ts.apiStatus)
			//nolint:errcheck // not checking err here.
			fmt.Fprint(w, ts.apiBody)
		default:
			path := r.URL.Path
			ts.imageHits[path]++
			ts.imageQuery[path] = r.URL.RawQuery
			if h, ok := ts.imageHandlers[path]; ok {
				h(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			//nolint:errcheck // not checking err here.
			w.Write([]byte("fake-image-bytes-" + path))
		}
	}))
	t.Cleanup(ts.srv.Close)
	return ts
}

func (ts *testServer) tweetsBody(tweets string) {
	ts.apiBody = `{"status":"success","data":{"tweets":[` + tweets + `]},"has_next_page":false,"next_cursor":""}`
}

func (ts *testServer) newCollector(t *testing.T, dir string) *TwitterAPICollector {
	t.Helper()
	return &TwitterAPICollector{
		Account:     "SOAPA_Oax",
		APIKey:      "test-key",
		DownloadDir: dir,
		BaseURL:     ts.srv.URL,
		Log:         slog.Default(),
		HTTPClient:  ts.srv.Client(),
	}
}

func TestHappyPath(t *testing.T) {
	ts := newTestServer(t)
	ts.tweetsBody(fmt.Sprintf(`
		{"id":"1","text":"HoyLlegaElAgua test mañana","extendedEntities":{"media":[{"type":"photo","media_url_https":%q}]}},
		{"id":"2","text":"no hashtag","extendedEntities":{"media":[{"type":"photo","media_url_https":%q}]}},
		{"id":"3","text":"HoyLlegaElAgua video","extendedEntities":{"media":[{"type":"video","media_url_https":%q}]}}
	`, ts.srv.URL+"/media/AAA.jpg", ts.srv.URL+"/media/BBB.jpg", ts.srv.URL+"/media/CCC.mp4"))

	dir := t.TempDir()
	c := ts.newCollector(t, dir)
	files, err := c.DownloadImages()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %d (%v)", len(files), files)
	}
	want := filepath.Join(dir, "media%2FAAA.jpg")
	if files[0] != want {
		t.Errorf("got %q, want %q", files[0], want)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "fake-image-bytes-/media/AAA.jpg" {
		t.Errorf("unexpected content %q", b)
	}
	if got := ts.imageQuery["/media/AAA.jpg"]; got != "name=orig" {
		t.Errorf("expected name=orig query, got %q", got)
	}
	// The non-hashtag tweet's image must not be fetched.
	if ts.imageHits["/media/BBB.jpg"] != 0 {
		t.Errorf("image for non-hashtag tweet was fetched")
	}
}

// Media download adds `name=orig` to the URL, and keeps the other query params.
func TestNameOrigAppendedWithExistingQuery(t *testing.T) {
	ts := newTestServer(t)
	ts.tweetsBody(fmt.Sprintf(`
		{"id":"1","text":"HoyLlegaElAgua","extendedEntities":{"media":[{"type":"photo","media_url_https":%q}]}}
	`, ts.srv.URL+"/media/AAA.jpg?foo=bar"))

	dir := t.TempDir()
	c := ts.newCollector(t, dir)
	if _, err := c.DownloadImages(); err != nil {
		t.Fatal(err)
	}
	if got := ts.imageQuery["/media/AAA.jpg"]; got != "foo=bar&name=orig" {
		t.Errorf("unexpected query %q", got)
	}
}

func TestLastTweetsAPIErrors(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   string
	}{
		"http 500":            {status: http.StatusInternalServerError, body: `{"error":"boom"}`, want: "HTTP 500"},
		"http 401":            {status: http.StatusUnauthorized, body: `{"error":"bad key"}`, want: "HTTP 401"},
		"api error":           {status: http.StatusOK, body: `{"status":"error","msg":"user not found"}`, want: "user not found"},
		"api error empty msg": {status: http.StatusOK, body: `{"status":"error"}`, want: "unknown error"},
		"invalid json":        {status: http.StatusOK, body: `{not json`, want: "decode"},
		"success":             {status: http.StatusOK, body: `{"status":"success","data":{"tweets":[]}}`, want: ""},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t)
			ts.apiStatus = tc.status
			ts.apiBody = tc.body

			c := ts.newCollector(t, t.TempDir())
			_, err := c.DownloadImages()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

// Image download failures must not fail the whole run.
func TestImageDownloadFailuresAreSkipped(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"http 404": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		},
		"http 500": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		},
		"non-image content type": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			//nolint:errcheck // not checking err here.
			fmt.Fprint(w, "<html>nope</html>")
		},
		"truncated body": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", "1000")
			//nolint:errcheck // not checking err here.
			fmt.Fprint(w, "too short")
		},
	}

	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t)
			ts.tweetsBody(fmt.Sprintf(`
				{"id":"1","text":"HoyLlegaElAgua","extendedEntities":{"media":[{"type":"photo","media_url_https":%q}]}}
			`, ts.srv.URL+"/media/AAA.jpg"))
			ts.imageHandlers["/media/AAA.jpg"] = h

			dir := t.TempDir()
			c := ts.newCollector(t, dir)
			files, err := c.DownloadImages()
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if len(files) != 0 {
				t.Fatalf("expected no files, got %v", files)
			}
			if _, err := os.Stat(filepath.Join(dir, "media%2FAAA.jpg")); !os.IsNotExist(err) {
				t.Error("dest file should not exist after failed download")
			}
			// No temp files should be left behind.
			matches, _ := filepath.Glob(filepath.Join(dir, ".download-*"))
			if len(matches) != 0 {
				t.Errorf("temp files left behind: %v", matches)
			}
		})
	}
}

// One failing image must not prevent other images in the same tweet
// from being downloaded.
func TestPartialFailureStillDownloadsOthers(t *testing.T) {
	ts := newTestServer(t)
	ts.tweetsBody(fmt.Sprintf(`
		{"id":"1","text":"HoyLlegaElAgua","extendedEntities":{"media":[
			{"type":"photo","media_url_https":%q},
			{"type":"photo","media_url_https":%q}
		]}}
	`, ts.srv.URL+"/media/BAD.jpg", ts.srv.URL+"/media/GOOD.jpg"))
	ts.imageHandlers["/media/BAD.jpg"] = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}

	dir := t.TempDir()
	c := ts.newCollector(t, dir)
	files, err := c.DownloadImages()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != filepath.Join(dir, "media%2FGOOD.jpg") {
		t.Fatalf("unexpected files: %v", files)
	}
}

// An already-downloaded image is not fetched or returned again.
func TestCachedImageIsNotRefetched(t *testing.T) {
	ts := newTestServer(t)
	ts.tweetsBody(fmt.Sprintf(`
		{"id":"1","text":"HoyLlegaElAgua","extendedEntities":{"media":[{"type":"photo","media_url_https":%q}]}}
	`, ts.srv.URL+"/media/AAA.jpg"))

	dir := t.TempDir()
	dest := filepath.Join(dir, "media%2FAAA.jpg")
	if err := os.WriteFile(dest, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}

	c := ts.newCollector(t, dir)
	files, err := c.DownloadImages()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("expected no files, got %v", files)
	}
	if ts.imageHits["/media/AAA.jpg"] != 0 {
		t.Error("cached image was refetched")
	}
	b, _ := os.ReadFile(dest)
	if string(b) != "original" {
		t.Error("cached file was modified")
	}
}

// Tweets with no usable media (missing URL, missing extendedEntities) are skipped.
func TestTweetsWithoutUsableMediaAreSkipped(t *testing.T) {
	ts := newTestServer(t)
	ts.tweetsBody(`
		{"id":"1","text":"HoyLlegaElAgua"},
		{"id":"2","text":"HoyLlegaElAgua","extendedEntities":{"media":[]}},
		{"id":"3","text":"HoyLlegaElAgua","extendedEntities":{"media":[{"type":"photo"}]}},
		{"id":"4","text":"HoyLlegaElAgua","extendedEntities":{"media":[{"type":"photo","mediaUrlHttps":""}]}}
	`)

	c := ts.newCollector(t, t.TempDir())
	files, err := c.DownloadImages()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("expected no files, got %v", files)
	}
}

// The camelCase mediaUrlHttps fallback field is honored.
func TestMediaURLHttpsFallbackField(t *testing.T) {
	ts := newTestServer(t)
	ts.tweetsBody(fmt.Sprintf(`
		{"id":"1","text":"HoyLlegaElAgua","extendedEntities":{"media":[{"type":"photo","mediaUrlHttps":%q}]}}
	`, ts.srv.URL+"/media/AAA.jpg"))

	dir := t.TempDir()
	c := ts.newCollector(t, dir)
	files, err := c.DownloadImages()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %v", files)
	}
}

// The media filename is derived from the URL path, percent-encoded, and the
// query string does not leak into the filename.
func TestFilenameFromURLPath(t *testing.T) {
	ts := newTestServer(t)
	ts.tweetsBody(fmt.Sprintf(`
		{"id":"1","text":"HoyLlegaElAgua","extendedEntities":{"media":[{"type":"photo","media_url_https":%q}]}}
	`, ts.srv.URL+"/media/Ab_Cd-Ef.jpg"))

	dir := t.TempDir()
	c := ts.newCollector(t, dir)
	files, err := c.DownloadImages()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "media%2FAb_Cd-Ef.jpg")
	if len(files) != 1 || files[0] != want {
		t.Fatalf("got %v, want [%s]", files, want)
	}
}
