package images

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gabehf/koito/queue"
	"github.com/rs/zerolog"
)

func testAlbum(title, artist, cover string) DeezerAlbum {
	return DeezerAlbum{
		Title:   title,
		Artist:  DeezerAlbumArtist{Name: artist},
		CoverXL: cover,
	}
}

func TestNormalizeMatchTextMapsDashesToSpaces(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "ASCII hyphen in artist", in: "ANAND-MILIND", want: "anand milind"},
		{name: "ASCII hyphen in title", in: "Rock-N-Roll", want: "rock n roll"},
		{name: "en dash", in: "The–Band", want: "the band"},
		{name: "em dash", in: "The—Band", want: "the band"},
		{name: "whitespace collapse", in: "  Anand  -  Milind  ", want: "anand milind"},
		{name: "quotes stay normalized", in: "Don’t–Stop", want: "don't stop"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeMatchText(tt.in); got != tt.want {
				t.Errorf("normalizeMatchText(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestAlbumArtworkTitleMatching(t *testing.T) {
	tests := []struct {
		name         string
		target       string
		candidates   []string
		artists      []string
		allowVarious bool
		want         string
	}{
		{
			name:       "punctuation and ampersand",
			target:     "Power, Corruption & Lies",
			candidates: []string{"Power corruption and lies"},
			artists:    []string{"Bebe Rexha"}, want: "image-0",
		},
		{
			name:       "accented title",
			target:     "Déjà Vu",
			candidates: []string{"Deja Vu"},
			artists:    []string{"Bebe Rexha"}, want: "image-0",
		},
		{
			name:       "remaster brackets and dash",
			target:     "My Sweet Lord (2014 Remaster)",
			candidates: []string{"My Sweet Lord - 2014 Remaster"},
			artists:    []string{"Bebe Rexha"}, want: "image-0",
		},
		{
			name:       "different remaster stays distinct",
			target:     "My Sweet Lord (2014 Remaster)",
			candidates: []string{"My Sweet Lord - 2020 Remaster"},
			artists:    []string{"Bebe Rexha"},
		},
		{
			name:       "non-Latin combining marks stay distinct",
			target:     "क़",
			candidates: []string{"क"},
			artists:    []string{"Bebe Rexha"},
		},
		{
			name:       "single with featured artist and square brackets",
			target:     "Die for a Man (Galantis Remix)",
			candidates: []string{"Die for a Man (feat. Lil Uzi Vert) [Galantis Remix] - Single"},
			artists:    []string{"Bebe Rexha"}, want: "image-0",
		},
		{
			name:       "Deezer featured artist",
			target:     "Die for a Man (Galantis Remix)",
			candidates: []string{"Die For a Man (feat. Lil Uzi Vert) (Galantis Remix)"},
			artists:    []string{"Bebe Rexha"}, want: "image-0",
		},
		{
			name:       "remove nested and unicode brackets without losing contents",
			target:     "Song remix live version",
			candidates: []string{"Song {remix [live (version)]}"},
			artists:    []string{"Bebe Rexha"}, want: "image-0",
		},
		{
			name:       "Unicode and angle brackets",
			target:     "Song remix live",
			candidates: []string{"Song 【remix】 <live>"},
			artists:    []string{"Bebe Rexha"}, want: "image-0",
		},
		{
			name:       "inline featuring credit",
			target:     "Song [Remix]",
			candidates: []string{"Song (Remix) featuring Other - Single"},
			artists:    []string{"Bebe Rexha"}, want: "image-0",
		},
		{
			name:       "exact title preferred over earlier fallback",
			target:     "Song (Remix)",
			candidates: []string{"Song [Remix] - Single", "Song (Remix)"},
			artists:    []string{"Bebe Rexha", "Bebe Rexha"}, want: "image-1",
		},
		{
			name:       "wrong remix remains distinct",
			target:     "Song (Galantis Remix)",
			candidates: []string{"Song (feat. Other) [Other Remix] - Single"},
			artists:    []string{"Bebe Rexha"},
		},
		{
			name:       "deluxe remains distinct",
			target:     "Song",
			candidates: []string{"Song (Deluxe)"},
			artists:    []string{"Bebe Rexha"},
		},
		{
			name:       "wrong artist rejected",
			target:     "Song (Remix)",
			candidates: []string{"Song [Remix] - Single"},
			artists:    []string{"Other"},
		},
		{
			name:       "exact various artist preferred over fallback",
			target:     "Song (Remix)",
			candidates: []string{"Song [Remix] - Single", "Song (Remix)"},
			artists:    []string{"Bebe Rexha", "Various Artists"}, allowVarious: true, want: "image-1",
		},
		{
			name:       "matching artist preferred to various at same title level",
			target:     "Song (Remix)",
			candidates: []string{"Song [Remix]", "Song {Remix}"},
			artists:    []string{"Various Artists", "Bebe Rexha"}, allowVarious: true, want: "image-1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var deezer []DeezerAlbum
			for i, title := range tt.candidates {
				image := fmt.Sprintf("image-%d", i)
				deezer = append(deezer, testAlbum(title, tt.artists[i], image))
			}
			log := zerolog.Nop()
			if got := matchDeezerAlbum(&log, deezer, []string{"Bebe Rexha"}, []string{tt.target}, tt.allowVarious); got != tt.want {
				t.Errorf("Deezer match = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAlbumArtworkSoundtrackMatching(t *testing.T) {
	const artist = "Artist"
	const appleArtwork = "https://is1.mzstatic.com/{w}x{h}.jpg"
	l := zerolog.Nop()
	for _, tt := range []struct {
		name, target, candidate string
		want                    bool
	}{
		{"colon and brackets", "The Odyssey: Original Motion Picture Soundtrack", "The Odyssey (Original Motion Picture Soundtrack)", true},
		{"missing suffix", "The Odyssey (Original Motion Picture Soundtrack)", "The Odyssey", true},
		{"suffix on candidate", "The Odyssey", "The Odyssey (ORIGINAL MOTION PICTURE SOUNDTRACK)", true},
		{"preserve edition", "The Odyssey: Original Motion Picture Soundtrack (Deluxe)", "The Odyssey (Deluxe)", true},
		{"different edition", "The Odyssey (Original Motion Picture Soundtrack) (Deluxe)", "The Odyssey", false},
		{"different title", "The Odyssey (Original Motion Picture Soundtrack)", "Other (Original Motion Picture Soundtrack)", false},
		{"different suffix", "The Odyssey", "The Odyssey (Original Television Soundtrack)", false},
		{"partial label", "The Odyssey", "The Odyssey (Original Motion Picture Soundtracks)", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			deezer := matchDeezerAlbum(&l, []DeezerAlbum{testAlbum(tt.candidate, artist, "cover.jpg")}, []string{artist}, []string{tt.target}, false)
			if (deezer != "") != tt.want {
				t.Errorf("Deezer match = %q, want match %v", deezer, tt.want)
			}
			apple, err := matchAppleMusicAlbum(&l, []appleMusicAlbum{appleTestAlbum(tt.candidate, artist, appleArtwork)}, []string{artist}, []string{tt.target}, false)
			if err != nil || (apple != "") != tt.want {
				t.Errorf("Apple match = %q, error %v, want match %v", apple, err, tt.want)
			}
		})
	}

	target := "The Odyssey (Original Motion Picture Soundtrack)"
	deezer := []DeezerAlbum{testAlbum("The Odyssey", artist, "fallback.jpg"), testAlbum(target, artist, "exact.jpg")}
	if got := matchDeezerAlbum(&l, deezer, []string{artist}, []string{target}, false); got != "exact.jpg" {
		t.Errorf("Deezer exact title = %q", got)
	}
	albums := []appleMusicAlbum{
		appleTestAlbum("The Odyssey", artist, appleArtwork),
		appleTestAlbum(target, artist, "https://is1.mzstatic.com/exact/{w}x{h}.jpg"),
	}
	apple, err := matchAppleMusicAlbum(&l, albums, []string{artist}, []string{target}, false)
	if err != nil || apple != "https://is1.mzstatic.com/exact/1200x1200.jpg" {
		t.Errorf("Apple exact title = %q, error %v", apple, err)
	}
}

func TestAlbumArtworkTitleMatchingProviderLookups(t *testing.T) {
	const title = "Die for a Man (Galantis Remix)"
	const artist = "Bebe Rexha"
	t.Run("Deezer", func(t *testing.T) {
		c, _ := newAlbumSearchClient(t, map[string][]DeezerAlbum{
			title + " " + artist: {testAlbum("Die For a Man (feat. Lil Uzi Vert) (Galantis Remix)", artist, "cover.jpg")},
		})
		got, err := c.GetAlbumImages(context.Background(), []string{artist}, nil, title, nil)
		if err != nil || got != "cover.jpg" {
			t.Fatalf("got %q, error %v", got, err)
		}
	})
}

func TestArtistArtworkNameMatching(t *testing.T) {
	tests := []struct {
		name       string
		target     string
		candidates []string
		want       string
	}{
		{"accent", "Beyoncé", []string{"Beyonce"}, "image-0"},
		{"punctuation and ampersand", "Earth, Wind & Fire", []string{"Earth Wind and Fire"}, "image-0"},
		{"brackets", "Artist [Live]", []string{"Artist (Live)"}, "image-0"},
		{"featured artist", "Artist", []string{"Artist (feat. Guest)"}, "image-0"},
		{"exact preferred", "Beyoncé", []string{"Beyonce", "Beyoncé"}, "image-1"},
		{"unrelated name", "Artist", []string{"Other"}, ""},
		{"album suffix retained", "Artist", []string{"Artist - Single"}, ""},
		{"non-Latin combining mark retained", "क़", []string{"क"}, ""},
		{"empty normalized name", "[]", []string{"()"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var artists []DeezerArtist
			var albums []DeezerAlbum
			for i, candidate := range tt.candidates {
				image := fmt.Sprintf("image-%d", i)
				artists = append(artists, DeezerArtist{Name: candidate, PictureXL: image})
				albums = append(albums, testAlbum("Album", candidate, image))
			}
			log := zerolog.Nop()
			if got := matchDeezerArtist(&log, artists, tt.target); got != tt.want {
				t.Errorf("artist image = %q, want %q", got, tt.want)
			}
			if got := matchDeezerAlbum(&log, albums, []string{tt.target}, []string{"Album"}, false); got != tt.want {
				t.Errorf("album image = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestArtistArtworkNameMatchingProviderLookups(t *testing.T) {
	c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/artist":
			json.NewEncoder(w).Encode(DeezerArtistResponse{Data: []DeezerArtist{
				{Name: "Earth Wind and Fire", PictureXL: "artist.jpg"},
			}})
		case "/search/album":
			json.NewEncoder(w).Encode(DeezerAlbumResponse{Data: []DeezerAlbum{
				testAlbum("Album", "Earth Wind and Fire", "album.jpg"),
			}})
		}
	})
	const artist = "Earth, Wind & Fire"
	got, err := c.GetArtistImages(context.Background(), []string{artist})
	if err != nil || got != "artist.jpg" {
		t.Fatalf("artist image = %q, error %v", got, err)
	}
	got, err = c.GetAlbumImages(context.Background(), []string{artist}, nil, "Album", nil)
	if err != nil || got != "album.jpg" {
		t.Fatalf("album image = %q, error %v", got, err)
	}
}

func newTestDeezerClient(t *testing.T, handler http.HandlerFunc) *DeezerClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := &DeezerClient{
		url:          srv.URL,
		userAgent:    "koito-test",
		requestQueue: queue.NewRequestQueue(100, 100),
		now:          time.Now,
	}
	t.Cleanup(c.Shutdown)
	return c
}

func newAlbumSearchClient(t *testing.T, results map[string][]DeezerAlbum) (*DeezerClient, *[]string) {
	t.Helper()
	var queries []string
	c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search/album" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query().Get("q")
		queries = append(queries, q)
		json.NewEncoder(w).Encode(DeezerAlbumResponse{Data: results[q]})
	})
	return c, &queries
}

func TestGetAlbumImages(t *testing.T) {
	other := testAlbum("Pathways", "The Birthday Massacre", "other.jpg")
	right := testAlbum("Pathways", "Meltt", "meltt.jpg")
	va := testAlbum("Pathways", "Various Artists", "va.jpg")
	placeholder := testAlbum("Pathways", "Meltt", "https://cdn-images.dzcdn.net/images/cover/"+deezerPlaceholderHash+"/1000x1000.jpg")
	emptyCover := testAlbum("Pathways", "Meltt", "")

	tests := []struct {
		name         string
		queryArtists []string
		matchArtists []string
		album        string
		albumAliases []string
		results      map[string][]DeezerAlbum
		want         string
		wantQueries  []string
	}{
		{
			name:         "single artist title+artist match",
			queryArtists: []string{"Meltt"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"Pathways Meltt": {right}},
			want:         "meltt.jpg",
			wantQueries:  []string{"Pathways Meltt"},
		},
		{
			name:         "multi-artist order: all artists, then each artist, then title only",
			queryArtists: []string{"Alice", "Bob"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{},
			want:         "",
			wantQueries:  []string{"Pathways Alice Bob", "Pathways Alice", "Pathways Bob", "Pathways"},
		},
		{
			name:         "matches via alias in matchArtists without adding alias to query string",
			queryArtists: []string{"Meltt"},
			matchArtists: []string{"Meltt", "Meltt Official"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"Pathways Meltt": {testAlbum("Pathways", "Meltt Official", "meltt.jpg")}},
			want:         "meltt.jpg",
			wantQueries:  []string{"Pathways Meltt"},
		},
		{
			name:         "title-only fallback matches Various Artists",
			queryArtists: []string{"Meltt"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"Pathways": {other, va}},
			want:         "va.jpg",
			wantQueries:  []string{"Pathways Meltt", "Pathways"},
		},
		{
			name:         "title-only fallback prefers listed artist over Various Artists",
			queryArtists: []string{"Meltt"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"Pathways": {va, right}},
			want:         "meltt.jpg",
			wantQueries:  []string{"Pathways Meltt", "Pathways"},
		},
		{
			name:         "returns ErrNotFound instead of unrelated artist",
			queryArtists: []string{"Meltt"},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{"Pathways Meltt": {other}, "Pathways": {other}},
			want:         "",
			wantQueries:  []string{"Pathways Meltt", "Pathways"},
		},
		{
			name:         "does not strip Deluxe edition suffix",
			queryArtists: []string{"Tame Impala"},
			album:        "Currents (Deluxe)",
			results:      map[string][]DeezerAlbum{"Currents (Deluxe) Tame Impala": {testAlbum("Currents", "Tame Impala", "normal.jpg")}},
			want:         "",
			wantQueries:  []string{"Currents (Deluxe) Tame Impala", "Currents (Deluxe)"},
		},
		{
			name:         "skips empty and placeholder cover_xl and falls back to cover_big",
			queryArtists: []string{"Meltt"},
			album:        "Pathways",
			results: map[string][]DeezerAlbum{
				"Pathways Meltt": {
					emptyCover,
					placeholder,
					{Title: "Pathways", Artist: DeezerAlbumArtist{Name: "Meltt"}, CoverBig: "big.jpg"},
				},
			},
			want:        "big.jpg",
			wantQueries: []string{"Pathways Meltt"},
		},
		{
			name:         "empty album makes no requests",
			queryArtists: []string{"Meltt"},
			album:        "   ",
			results:      map[string][]DeezerAlbum{},
			want:         "",
			wantQueries:  nil,
		},
		{
			name:         "falls back to album alias with ASCII ordered first",
			queryArtists: []string{"Artist"},
			album:        "Primary",
			albumAliases: []string{"日本語", "Romanized", "Primary"},
			results:      map[string][]DeezerAlbum{"Romanized Artist": {testAlbum("Romanized", "Artist", "rom.jpg")}},
			want:         "rom.jpg",
			wantQueries:  []string{"Primary Artist", "Primary", "Romanized Artist"},
		},
		{
			name:         "matches album alias returned by primary query in one request",
			queryArtists: []string{"Artist"},
			album:        "Primary",
			albumAliases: []string{"Alt Title"},
			results:      map[string][]DeezerAlbum{"Primary Artist": {testAlbum("Alt Title", "Artist", "alt.jpg")}},
			want:         "alt.jpg",
			wantQueries:  []string{"Primary Artist"},
		},
		{
			name:         "caps alternate album aliases at 3",
			queryArtists: []string{"Artist"},
			album:        "Primary",
			albumAliases: []string{"A1", "A2", "A3", "A4"},
			results:      map[string][]DeezerAlbum{},
			want:         "",
			wantQueries:  []string{"Primary Artist", "Primary", "A1 Artist", "A1", "A2 Artist", "A2", "A3 Artist", "A3"},
		},
		{
			name:         "deduplicates artists ignoring case",
			queryArtists: []string{"Meltt", "meltt", "  MELTT  ", ""},
			album:        "Pathways",
			results:      map[string][]DeezerAlbum{},
			want:         "",
			wantQueries:  []string{"Pathways Meltt", "Pathways"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, queries := newAlbumSearchClient(t, tt.results)
			got, err := c.GetAlbumImages(context.Background(), tt.queryArtists, tt.matchArtists, tt.album, tt.albumAliases)
			if got != tt.want {
				t.Errorf("GetAlbumImages() = %q, want %q", got, tt.want)
			}
			if (err != nil) != (tt.want == "") {
				t.Errorf("GetAlbumImages() error = %v, want error only when no image", err)
			}
			if tt.want == "" && !errors.Is(err, ErrNotFound) {
				t.Errorf("GetAlbumImages() error = %v, want ErrNotFound", err)
			}
			if !reflect.DeepEqual(*queries, tt.wantQueries) {
				t.Errorf("GetAlbumImages() queries = %v, want %v", *queries, tt.wantQueries)
			}
		})
	}
}

func TestGetArtistImagesContinuesAndSkipsPlaceholders(t *testing.T) {
	var seen []string
	c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		seen = append(seen, q)
		switch q {
		case "EmptyArtist":
			json.NewEncoder(w).Encode(DeezerArtistResponse{Data: nil})
		case "RealArtist":
			json.NewEncoder(w).Encode(DeezerArtistResponse{Data: []DeezerArtist{
				{Name: "RealArtist", PictureXL: "https://cdn-images.dzcdn.net/images/artist/" + deezerPlaceholderHash + "/1000x1000.jpg"},
				{Name: "RealArtist", PictureBig: "https://cdn-images.dzcdn.net/images/artist/abc/500x500.jpg"},
			}})
		}
	})

	got, err := c.GetArtistImages(context.Background(), []string{"EmptyArtist", "RealArtist"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "https://cdn-images.dzcdn.net/images/artist/abc/500x500.jpg" {
		t.Fatalf("got %q, want fallback picture_big", got)
	}
	if !reflect.DeepEqual(seen, []string{"EmptyArtist", "RealArtist"}) {
		t.Fatalf("queried %v, want [EmptyArtist RealArtist]", seen)
	}
}

func TestDeezerAPIErrorClassificationAndGlobalCooldown(t *testing.T) {
	t.Run("HTTP 200 JSON code 4 triggers ErrRateLimited and global cooldown", func(t *testing.T) {
		var calls atomic.Int32
		c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"type": "Exception", "message": "Quota limit exceeded", "code": 4},
			})
		})

		_, err := c.GetAlbumImages(context.Background(), []string{"Tame Impala"}, nil, "Currents", nil)
		if !errors.Is(err, ErrRateLimited) {
			t.Fatalf("expected ErrRateLimited, got %v", err)
		}
		if errors.Is(err, ErrNotFound) {
			t.Fatalf("quota error must not be ErrNotFound")
		}

		// Subsequent call must short-circuit without hitting HTTP during cooldown.
		_, err = c.GetAlbumImages(context.Background(), []string{"Other"}, nil, "Album", nil)
		if !errors.Is(err, ErrRateLimited) {
			t.Fatalf("expected ErrRateLimited during cooldown, got %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected 1 HTTP call during cooldown, got %d", got)
		}
	})

	t.Run("HTTP 200 JSON code 800 returns ErrNotFound", func(t *testing.T) {
		c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"type": "DataException", "message": "no data", "code": 800},
			})
		})

		_, err := c.GetAlbumImages(context.Background(), []string{"Meltt"}, nil, "Pathways", nil)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
	})

	t.Run("HTTP 429 returns ErrRateLimited", func(t *testing.T) {
		c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "120")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		})

		_, err := c.GetAlbumImages(context.Background(), []string{"Meltt"}, nil, "Pathways", nil)
		if !errors.Is(err, ErrRateLimited) {
			t.Fatalf("expected ErrRateLimited, got %v", err)
		}
		if !strings.Contains(err.Error(), "429") {
			t.Errorf("expected 429 status in error, got %q", err.Error())
		}
	})

	t.Run("invalid JSON returns transient error", func(t *testing.T) {
		c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("<html>gateway error</html>"))
		})

		_, err := c.GetAlbumImages(context.Background(), []string{"Meltt"}, nil, "Pathways", nil)
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("expected transient error, got %v", err)
		}
	})

	t.Run("cancelled context sends no request", func(t *testing.T) {
		var calls atomic.Int32
		c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := c.GetAlbumImages(ctx, []string{"Meltt"}, nil, "Pathways", nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("expected 0 HTTP calls, got %d", calls.Load())
		}
	})
}

func TestDeezerAuthHeader(t *testing.T) {
	t.Run("sends Authorization header when configured", func(t *testing.T) {
		var gotAuth string
		c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			json.NewEncoder(w).Encode(DeezerAlbumResponse{Data: []DeezerAlbum{testAlbum("Pathways", "Meltt", "meltt.jpg")}})
		})
		c.authHeader = "Bearer secret-key"

		_, err := c.GetAlbumImages(context.Background(), []string{"Meltt"}, nil, "Pathways", nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotAuth != "Bearer secret-key" {
			t.Errorf("Authorization header = %q, want %q", gotAuth, "Bearer secret-key")
		}
	})

	t.Run("omits Authorization header when unset", func(t *testing.T) {
		var gotAuth string
		c := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			json.NewEncoder(w).Encode(DeezerAlbumResponse{Data: []DeezerAlbum{testAlbum("Pathways", "Meltt", "meltt.jpg")}})
		})

		_, err := c.GetAlbumImages(context.Background(), []string{"Meltt"}, nil, "Pathways", nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotAuth != "" {
			t.Errorf("Authorization header = %q, want empty", gotAuth)
		}
	})
}
