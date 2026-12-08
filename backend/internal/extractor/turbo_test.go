// SPDX-License-Identifier: MIT

package extractor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JohanLindvall/HeapLeach/internal/config"
	"github.com/JohanLindvall/HeapLeach/internal/httpx"
)

// turboServer stands in for the signing endpoint, which lives on the site's
// own origin — that is what lets the extractor be tested end to end offline.
func turboServer(t *testing.T, handle func(id string) (int, string)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/sign" {
			t.Errorf("path = %q, want /api/sign", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		status, payload := handle(r.URL.Query().Get("v"))
		w.Header().Set(httpx.HeaderContentType, httpx.ContentTypeJSON)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestTurboExtractSignsAndDefersResolution(t *testing.T) {
	var calls int
	srv := turboServer(t, func(id string) (int, string) {
		if id != "abc123" {
			t.Errorf("signed id = %q, want abc123", id)
		}
		calls++
		return http.StatusOK, `{"success":true,` +
			`"url":"https://cdn.example.test/v/abc123.mp4?token=t` + strings.Repeat("x", calls) + `",` +
			`"original_filename":"a clip.mp4","filename":"abc123.mp4"}`
	})

	turbo := NewTurbo(testClient())
	u, _ := ParseURL(srv.URL + "/e/abc123")
	res, err := turbo.Extract(context.Background(), u, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 1 {
		t.Fatalf("got %d files, want 1", len(res.Files))
	}
	file := res.Files[0]
	if file.Name != "a clip.mp4" {
		t.Errorf("name = %q, want the original filename", file.Name)
	}
	if file.Resolve == nil {
		t.Fatal("no resolver; turbo links expire and must be re-signed per attempt")
	}

	// Each attempt signs afresh, so a link signed while an item waited its
	// turn is never the one fetched.
	target, err := file.Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if target.URL == file.URL {
		t.Error("the resolver handed back the extraction-time link")
	}
	if calls != 2 {
		t.Errorf("signing endpoint called %d times, want once at extract and once at resolve", calls)
	}
}

func TestTurboExtractReportsARefusal(t *testing.T) {
	srv := turboServer(t, func(string) (int, string) {
		return http.StatusOK, `{"success":false,"message":"file deleted"}`
	})

	turbo := NewTurbo(testClient())
	u, _ := ParseURL(srv.URL + "/d/gone99")
	_, err := turbo.Extract(context.Background(), u, Options{})
	if err == nil || !strings.Contains(err.Error(), "file deleted") {
		t.Errorf("err = %v, want the endpoint's own message", err)
	}
}

func TestTurboRecognise(t *testing.T) {
	tu := NewTurbo(nil)
	player := `<html><head><title>abc123.mp4</title></head><body><video id="player"></video>
		<script>fetch('/api/sign?v=' + vvid).then(r => r.json())</script></body></html>`
	watch := `<html><head><title>a clip.mp4 - Videos</title></head><body>
		<iframe class="player-frame" src="/embed/abc123" allow="fullscreen"></iframe></body></html>`
	expectRecognised(t, tu, htmlPage(t, "https://video.example.test/embed/abc123", player), true)
	expectRecognised(t, tu, htmlPage(t, "https://video.example.test/d/abc123", player), true)
	expectRecognised(t, tu, htmlPage(t, "https://video.example.test/v/abc123", watch), true)
	// The form and a title, without the signing call or the player's frame.
	expectRecognised(t, tu, htmlPage(t, "https://video.example.test/v/abc123", `<html><title>a clip.mp4 - Videos</title></html>`), false)
	expectRecognised(t, tu, htmlPage(t, "https://video.example.test/v/other", watch), false)
	// The signing call on a page of another form.
	expectRecognised(t, tu, htmlPage(t, "https://video.example.test/library", player), false)

	expectShape(t, tu, "https://video.example.test/embed/abc123", true)
	expectShape(t, tu, "https://video.example.test/d/abc123", true)
	expectShape(t, tu, "https://video.example.test/a/abc123", true)
	expectShape(t, tu, "https://video.example.test/e/abc123", false)
	expectShape(t, tu, "https://video.example.test/abc123", false)
}

const turboAlbumFixture = `<html><head><title>Field recordings — Example</title></head>
<body><h1>Field recordings</h1><script>
const ALBUM_ENC_ID = "album123";
const FILES = [
 { id:"first_1", name:"First  clip \u2014 \uD83C\uDFB5.mp4", size:12345, views:4, thumb:"https:\/\/cdn.example.test\/first.jpg", dur:10 },
 { id:"first_1", name:"Duplicate.mp4", size:12345 },
 { id:"second-2", name:"Second \"clip\" [final].mp4", size:67890, },
];
</script></body></html>`

func TestTurboAlbumRecognition(t *testing.T) {
	s := NewTurbo(nil)
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"album", turboAlbumFixture, true},
		{"empty", `<script>const ALBUM_ENC_ID="album123"; const FILES=[];</script>`, true},
		{"title only", `<title>Album — turbo.cr</title>`, false},
		{"different album", strings.ReplaceAll(turboAlbumFixture, "album123", "different"), false},
		{"missing identity", strings.ReplaceAll(turboAlbumFixture, "ALBUM_ENC_ID", "OTHER_ID"), false},
		{"missing files", strings.ReplaceAll(turboAlbumFixture, "FILES", "OTHER_FILES"), false},
		{"comment", "<script>/* const ALBUM_ENC_ID=\"album123\"; const FILES=[]; */</script>", false},
		{"quoted example", "<script>const example='const ALBUM_ENC_ID=\"album123\"; const FILES=[];';</script>", false},
		{"expression", strings.Replace(turboAlbumFixture, "size:12345", "size:12345+1", 1), false},
		{"truncated", strings.ReplaceAll(turboAlbumFixture, "];", ""), false},
		{"invalid id", strings.ReplaceAll(turboAlbumFixture, "first_1", "../wrong"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectRecognised(t, s, htmlPage(t, "https://video.example.test/a/album123", tc.body), tc.want)
		})
	}
	expectShape(t, s, "https://video.example.test/a/album123/", true)
	expectShape(t, s, "https://video.example.test/a/album123/extra", false)
}

func TestTurboAlbumQueuesMetadataAndSignsEachFileOnDemand(t *testing.T) {
	var pages, signs int
	var signedIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a/album123":
			pages++
			w.Header().Set(httpx.HeaderContentType, "text/html")
			_, _ = w.Write([]byte(turboAlbumFixture))
		case "/api/sign":
			signs++
			id := r.URL.Query().Get("v")
			signedIDs = append(signedIDs, id)
			origin := "http://" + r.Host
			if r.Header.Get(httpx.HeaderReferer) != origin+"/embed/"+id || r.Header.Get(httpx.HeaderOrigin) != origin {
				t.Errorf("signing headers = %v", r.Header)
			}
			_, _ = w.Write([]byte(`{"success":true,"url":"https://cdn.example.test/` + id + `.mp4?token=` + strings.Repeat("x", signs) + `","original_filename":"Signed name.mp4"}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	reg := NewRegistry(&config.Config{}, testClient())
	res, ex, err := reg.Extract(t.Context(), srv.URL+"/a/album123", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if ex.Name() != "turbo" || res.Title != "Field recordings" || len(res.Files) != 2 || res.Note != "" {
		t.Fatalf("extractor=%s result=%+v", ex.Name(), res)
	}
	if pages != 1 || signs != 0 {
		t.Fatalf("pages=%d signs=%d; want one album request only", pages, signs)
	}
	for i, want := range []struct {
		name string
		size int64
	}{
		{"First  clip — 🎵.mp4", 12345}, {`Second "clip" [final].mp4`, 67890},
	} {
		f := res.Files[i]
		if f.Name != want.name || f.Size != want.size || f.SizeApprox || f.URL != "" || f.Resolve == nil {
			t.Fatalf("file %d = %+v", i, f)
		}
		first, err := f.Resolve(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		next, err := f.Resolve(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if first.URL == next.URL || next.Name != "Signed name.mp4" || next.Headers[httpx.HeaderReferer] != srv.URL+"/" {
			t.Fatalf("fresh signing failed: first=%+v next=%+v", first, next)
		}
	}
	if got := strings.Join(signedIDs, ","); got != "first_1,first_1,second-2,second-2" {
		t.Fatalf("signed IDs = %s", got)
	}
}

func TestTurboAlbumLimitsAndFailures(t *testing.T) {
	for _, tc := range []struct {
		name, body          string
		limit               int
		wantNote, wantError string
	}{
		{"file cap", turboAlbumFixture, 1, fileLimitNote, ""},
		{"exact fit", turboAlbumFixture, 2, "", ""},
		{"empty", `<script>const ALBUM_ENC_ID="album123";const FILES=[];</script>`, 2, "", "contains no files"},
		{"missing", `<h1>Album unavailable</h1>`, 2, "", "no album file list"},
		{"malformed", strings.ReplaceAll(turboAlbumFixture, "];", ""), 2, "", "no album file list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/a/album123" {
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			u, _ := ParseURL(srv.URL + "/a/album123")
			res, err := NewTurbo(testClient()).Extract(t.Context(), u, Options{limits: Limits{Files: tc.limit, Sources: 1}})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Files) != tc.limit || res.Note != tc.wantNote {
				t.Fatalf("result=%+v", res)
			}
		})
	}
}

func TestTurboWithheldAlbumDoesNotSignAlbumID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	if NewTurbo(testClient()).Recognise(t.Context(), refusedProbe(t, srv.URL+"/a/album123")) {
		t.Fatal("recognised a withheld album by signing its album ID")
	}
}

func TestTurboAlbumUsesRedirectedOrigin(t *testing.T) {
	var signed bool
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a/album123":
			w.Header().Set(httpx.HeaderContentType, "text/html")
			_, _ = w.Write([]byte(turboAlbumFixture))
		case "/api/sign":
			signed = true
			_, _ = w.Write([]byte(`{"success":true,"url":"https://cdn.example.test/first.mp4"}`))
		default:
			t.Errorf("unexpected destination request: %s", r.URL.Path)
		}
	}))
	defer destination.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/a/old123" {
			t.Errorf("unexpected original request: %s", r.URL.Path)
		}
		http.Redirect(w, r, destination.URL+"/a/album123", http.StatusFound)
	}))
	defer origin.Close()
	u, _ := ParseURL(origin.URL + "/a/old123")
	res, err := NewTurbo(testClient()).Extract(t.Context(), u, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Files[0].Resolve(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !signed {
		t.Fatal("file was not signed on the redirected origin")
	}
}
