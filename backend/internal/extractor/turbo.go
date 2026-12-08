// SPDX-License-Identifier: MIT

package extractor

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/JohanLindvall/HeapLeach/internal/httpx"
	"github.com/JohanLindvall/HeapLeach/internal/util"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// turbo resolves turbo.cr video links (/embed/<id>, /d/<id>, /f/<id>).
//
// The player asks /api/sign for a URL carrying a token and an `exp`
// timestamp roughly twenty minutes out, so signing is deferred to download
// time via Resolve.

// NewTurbo builds the turbo.cr extractor.
func NewTurbo(client *httpx.Client) *Share { return newShare(client, &turboSite) }

// turboShape is a video page: the player (/embed/<id>), the download page
// (/d/<id>, /f/<id>) or the watch page (/v/<id>).
var turboShape = pathShape(`^/(embed|d|f|v)/[A-Za-z0-9_-]+/?$`)

var turboAlbumShape = pathShape(`^/a/[A-Za-z0-9_-]+/?$`)

// turboSignPath is the signing endpoint, which the player and the download
// page call with the id.
const turboSignPath = "/api/sign?v="

// turboSite takes a video page that uses the signing endpoint extract asks:
// the player and the download page call it from their script, and the watch
// page frames the player for the same id. Each link is one lazily-signed
// entry.
var turboSite = shareSite{
	name: "turbo",
	recognises: "video pages (`/embed/<id>`, `/d/<id>`, `/v/<id>`) whose player or download page " +
		"calls the `/api/sign?v=` signing endpoint, or that frame that player; albums (`/a/<id>`) " +
		"with an embedded `ALBUM_ENC_ID` and `FILES` list",
	forms: []shareForm{{turboShape, func(p *Page) bool {
		id := p.Segments()[1]
		return p.Has(turboSignPath) || p.frames(func(src *url.URL) bool { return src.Path == "/embed/"+id })
	}}, {turboAlbumShape, func(p *Page) bool {
		data := turboProbedAlbum(p)
		return data != nil && data.id == p.Segments()[1]
	}}},
	// A page the probe was kept from, by the signing endpoint at its origin
	// answering for the id: what extract reads.
	withheld: func(ctx context.Context, s *Share, p *Page) bool {
		segs := p.Segments()
		if len(segs) < 2 || !turboShape(p.Final) {
			return false
		}
		base, id := util.Origin(p.Final), segs[len(segs)-1]
		return withheldAsked(ctx, p, "turbo "+base+" "+id, func(ctx context.Context) bool {
			_, err := turboSign(ctx, s, base, id)
			return err == nil
		})
	},
	extract: func(ctx context.Context, s *Share, u *url.URL, opts Options) (*Result, error) {
		if turboAlbumShape(u) {
			return turboAlbum(ctx, s, u, opts)
		}
		segs := util.PathSegments(u)
		if len(segs) == 0 {
			return nil, fmt.Errorf("turbo: no video id in %s", u.Redacted())
		}
		id, base := segs[len(segs)-1], util.Origin(u)
		return signedResult(ctx, func(ctx context.Context) (*Target, error) { return turboSign(ctx, s, base, id) })
	},
}

type turboAlbumEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type turboAlbumData struct {
	id    string
	files []turboAlbumEntry
}

func turboProbedAlbum(p *Page) *turboAlbumData {
	return memo(p, "turbo.album", func() *turboAlbumData { return turboAlbumIn(p.HTML()) })
}

// The album embeds its entire list as JavaScript literals, with unquoted
// property names and trailing commas. Read tokens without running scripts;
// JSON decoding preserves escaped Unicode and whitespace inside filenames.
func turboAlbumIn(root *html.Node) *turboAlbumData {
	for _, script := range scriptTexts(root) {
		r := jsTokens{rest: script}
		data := &turboAlbumData{}
		for token := r.next(); token != ""; token = r.next() {
			if token != "const" && token != "let" && token != "var" {
				continue
			}
			key := r.next()
			if key != "ALBUM_ENC_ID" && key != "FILES" || r.next() != "=" {
				continue
			}
			if key == "ALBUM_ENC_ID" {
				if json.Unmarshal([]byte(r.next()), &data.id) != nil || r.next() != ";" {
					return nil
				}
			} else {
				var ok bool
				data.files, ok = turboAlbumEntries(&r)
				if !ok {
					return nil
				}
			}
			if data.id != "" && data.files != nil {
				return data
			}
		}
	}
	return nil
}

var turboID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func turboAlbumEntries(r *jsTokens) ([]turboAlbumEntry, bool) {
	if r.next() != "[" {
		return nil, false
	}
	entries := []turboAlbumEntry{}
	for token := r.next(); token != "]"; token = r.next() {
		if token != "{" {
			return nil, false
		}
		fields := make(map[string]json.RawMessage)
		for key := r.next(); key != "}"; key = r.next() {
			if strings.HasPrefix(key, `"`) {
				if json.Unmarshal([]byte(key), &key) != nil {
					return nil, false
				}
			}
			if !turboID.MatchString(key) || r.next() != ":" {
				return nil, false
			}
			value := r.next()
			if value == "-" {
				value += r.next()
			}
			if _, duplicate := fields[key]; duplicate || !json.Valid([]byte(value)) {
				return nil, false
			}
			fields[key] = json.RawMessage(value)
			switch r.next() {
			case "}":
				goto entry
			case ",":
			default:
				return nil, false
			}
		}
	entry:
		encoded, _ := json.Marshal(fields)
		var entry turboAlbumEntry
		if json.Unmarshal(encoded, &entry) != nil || !turboID.MatchString(entry.ID) {
			return nil, false
		}
		entries = append(entries, entry)
		switch r.next() {
		case "]":
			return entries, r.next() == ";"
		case ",":
		default:
			return nil, false
		}
	}
	return entries, r.next() == ";"
}

func turboAlbum(ctx context.Context, s *Share, u *url.URL, opts Options) (*Result, error) {
	root, final, err := fetchRoot(ctx, s.client, u, nil)
	if err != nil {
		return nil, fmt.Errorf("turbo: fetch album: %w", err)
	}
	var data *turboAlbumData
	if p := probedFor(ctx, s.client, u, nil); p != nil && p.HTML() == root {
		data = turboProbedAlbum(p)
	} else {
		data = turboAlbumIn(root)
	}
	if !turboAlbumShape(final) || data == nil || data.id != util.PathSegments(final)[1] {
		return nil, fmt.Errorf("turbo: no album file list (the album may be private or removed)")
	}
	if len(data.files) == 0 {
		return nil, fmt.Errorf("turbo: album contains no files")
	}
	res := &Result{Title: cmp.Or(firstText(root, atom.H1), albumTitle(root, final))}
	base := util.Origin(final)
	seen := make(map[string]bool)
	for _, entry := range data.files {
		if seen[entry.ID] {
			continue
		}
		if len(res.Files) == opts.maxFiles() {
			res.Note = fileLimitNote
			break
		}
		seen[entry.ID] = true
		res.Files = append(res.Files, File{
			Name: cmp.Or(entry.Name, entry.ID), Size: knownSize(entry.Size),
			Resolve: func(ctx context.Context) (*Target, error) {
				return turboSign(ctx, s, base, entry.ID)
			},
		})
	}
	return res, nil
}

// turboSign fetches a fresh signed URL for a video id.
func turboSign(ctx context.Context, s *Share, base, id string) (*Target, error) {
	var out struct {
		Success          bool   `json:"success"`
		URL              string `json:"url"`
		Filename         string `json:"filename"`
		OriginalFilename string `json:"original_filename"`
		Message          string `json:"message"`
	}
	endpoint := base + turboSignPath + url.QueryEscape(id)
	if err := s.client.GetJSON(ctx, endpoint,
		httpx.RefererOrigin(base+"/embed/"+id, base), &out); err != nil {
		return nil, fmt.Errorf("turbo: sign %s: %w", id, err)
	}
	if !out.Success || out.URL == "" {
		return nil, fmt.Errorf("turbo: sign %s: %s", id, cmp.Or(out.Message, "no url returned"))
	}
	return &Target{
		URL:     out.URL,
		Name:    cmp.Or(out.OriginalFilename, out.Filename, util.NameFromURL(out.URL), id),
		Size:    -1,
		Headers: httpx.SiteOrigin(base),
	}, nil
}
