package images

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gabehf/koito/internal/logger"
	"github.com/rs/zerolog"
)

func appleTestToken(kid, issuer string, expiry time.Time) string {
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": kid})
	payload, _ := json.Marshal(map[string]any{"iss": issuer, "exp": expiry.Unix()})
	return base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

func appleTestClient(t *testing.T, handler http.HandlerFunc) *appleMusicClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &appleMusicClient{
		webURL:     server.URL + "/us/browse",
		catalogURL: server.URL + "/v1/catalog",
		storefront: "us",
		client:     server.Client(),
		tokenLock:  make(chan struct{}, 1),
	}
}

func TestAppleMusicTokenDiscoveryAndConcurrentCache(t *testing.T) {
	token := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(time.Hour))
	expired := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(-time.Hour))
	unrelated := appleTestToken("other", "other", time.Now().Add(time.Hour))
	var pages, scripts atomic.Int32
	client := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != appleMusicUserAgent {
			t.Error("unexpected User-Agent")
		}
		switch r.URL.Path {
		case "/us/browse":
			pages.Add(1)
			fmt.Fprint(w, `<script src="/assets/index-test.js"></script>`)
		case "/assets/index-test.js":
			scripts.Add(1)
			fmt.Fprint(w, unrelated, " ", expired, " ", token)
		default:
			http.NotFound(w, r)
		}
	})

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := client.currentToken(context.Background())
			if err != nil {
				errs <- err
			} else if got != token {
				errs <- errors.New("wrong token selected")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if pages.Load() != 1 || scripts.Load() != 1 {
		t.Errorf("scrape requests: page=%d script=%d, want one each", pages.Load(), scripts.Load())
	}
}

func TestAppleMusicRefreshAfterUnauthorized(t *testing.T) {
	first := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(time.Hour))
	second := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(2*time.Hour))
	var scripts, searches atomic.Int32
	client := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/us/browse":
			fmt.Fprint(w, `<script src="/assets/index-test.js"></script>`)
		case "/assets/index-test.js":
			if scripts.Add(1) == 1 {
				fmt.Fprint(w, first)
			} else {
				fmt.Fprint(w, first, " ", second)
			}
		case "/v1/catalog/us/search":
			searches.Add(1)
			if r.URL.Query().Get("types") != "albums" || r.URL.Query().Get("term") != "song artist" {
				t.Error("catalog query did not contain the expected term and album type")
			}
			switch r.Header.Get("Authorization") {
			case "Bearer " + first:
				w.WriteHeader(http.StatusUnauthorized)
			case "Bearer " + second:
				fmt.Fprint(w, `{"results":{"albums":{"data":[]}}}`)
			default:
				t.Error("unexpected authorization token")
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			http.NotFound(w, r)
		}
	})
	_, err := client.search(context.Background(), "song artist")
	if err != nil {
		t.Fatal(err)
	}
	if scripts.Load() != 2 || searches.Load() != 2 {
		t.Errorf("requests: script=%d search=%d, want two each", scripts.Load(), searches.Load())
	}
}

func TestAppleMusicDiscoveryContinuesAfterScriptFailure(t *testing.T) {
	token := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(time.Hour))
	client := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/us/browse":
			fmt.Fprint(w, `<script src="/assets/index-missing.js"></script><script src="/assets/index-good.js"></script>`)
		case "/assets/index-good.js":
			fmt.Fprint(w, token)
		default:
			http.NotFound(w, r)
		}
	})
	got, err := client.currentToken(context.Background())
	if err != nil || got != token {
		t.Fatalf("token discovery failed after first script error: %v", err)
	}
}

func TestAppleMusicTokenRefreshBackoffAndCancellation(t *testing.T) {
	var pages atomic.Int32
	client := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		pages.Add(1)
		fmt.Fprint(w, `<html>no script</html>`)
	})
	for range 2 {
		if _, err := client.currentToken(context.Background()); err == nil {
			t.Fatal("expected token discovery failure")
		}
	}
	if pages.Load() != 1 {
		t.Fatalf("got %d requests during refresh backoff", pages.Load())
	}

	client.tokenLock <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.currentToken(ctx)
	<-client.tokenLock
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting for token lock: got %v, want context cancellation", err)
	}
}

func TestAppleMusicRateLimitCooldown(t *testing.T) {
	token := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(time.Hour))
	var searches atomic.Int32
	client := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/us/browse":
			fmt.Fprint(w, `<script src="/assets/index-test.js"></script>`)
		case "/assets/index-test.js":
			fmt.Fprint(w, token)
		case "/v1/catalog/us/search":
			searches.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	})
	for range 2 {
		_, err := client.search(context.Background(), "song")
		if !errors.Is(err, ErrRateLimited) {
			t.Fatalf("got %v, want rate-limited error", err)
		}
	}
	if searches.Load() != 1 {
		t.Fatalf("got %d catalog requests during cooldown", searches.Load())
	}
}

func appleTestAlbum(title, artist, artwork string) appleMusicAlbum {
	return appleMusicAlbum{Attributes: &appleMusicAlbumAttributes{
		Name: title, ArtistName: artist,
		Artwork: &appleMusicArtwork{URL: artwork, Width: 3000, Height: 3000},
	}}
}

func appleTestArtist(name, artwork string) appleMusicArtist {
	return appleMusicArtist{Attributes: &appleMusicArtistAttributes{
		Name: name,
		Artwork: &appleMusicArtwork{
			URL: artwork, Width: 3000, Height: 3000,
		},
	}}
}

func TestAppleMusicArtistMatching(t *testing.T) {
	const artwork = "https://is1.mzstatic.com/{w}x{h}.jpg"
	l := zerolog.Nop()
	for _, tt := range []struct {
		name, target, want string
		artists            []appleMusicArtist
		wantErr            bool
	}{
		{name: "accent", target: "Beyoncé", artists: []appleMusicArtist{appleTestArtist("Beyonce", artwork)}, want: "https://is1.mzstatic.com/1200x1200.jpg"},
		{name: "punctuation and ampersand", target: "Earth, Wind & Fire", artists: []appleMusicArtist{appleTestArtist("Earth Wind and Fire", artwork)}, want: "https://is1.mzstatic.com/1200x1200.jpg"},
		{name: "brackets and featured artist", target: "Artist [Live]", artists: []appleMusicArtist{appleTestArtist("Artist (Live) (feat. Guest)", artwork)}, want: "https://is1.mzstatic.com/1200x1200.jpg"},
		{name: "exact preferred", target: "Beyoncé", artists: []appleMusicArtist{
			appleTestArtist("Beyonce", artwork),
			appleTestArtist("Beyoncé", "https://is1.mzstatic.com/exact/{w}x{h}.jpg"),
		}, want: "https://is1.mzstatic.com/exact/1200x1200.jpg"},
		{name: "unrelated name", target: "Artist", artists: []appleMusicArtist{appleTestArtist("Other", artwork)}},
		{name: "album suffix retained", target: "Artist", artists: []appleMusicArtist{appleTestArtist("Artist - Single", artwork)}},
		{name: "missing artwork is transient", target: "Artist", artists: []appleMusicArtist{{Attributes: &appleMusicArtistAttributes{Name: "Artist"}}}, wantErr: true},
		{name: "invalid artwork is transient", target: "Artist", artists: []appleMusicArtist{appleTestArtist("Artist", "https://evil.example/{w}x{h}")}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := matchAppleMusicArtist(&l, tt.artists, tt.target)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("got %q, %v; want %q, error=%v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestAppleMusicArtistProviderFallback(t *testing.T) {
	token := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(time.Hour))
	for _, tt := range []struct {
		name, body, deezerImage, want string
		status                        int
		wantErr                       bool
	}{
		{
			name: "Apple preferred", status: http.StatusOK,
			body: `{"results":{"artists":{"data":[{"attributes":{"name":"Meltt","artwork":{"url":"https://is1.mzstatic.com/apple/{w}x{h}.jpg","width":1200,"height":1200}}}]}}}`,
			want: "https://is1.mzstatic.com/apple/1200x1200.jpg",
		},
		{name: "Deezer after no Apple match", status: http.StatusOK, body: `{"results":{}}`, deezerImage: "deezer.jpg", want: "deezer.jpg"},
		{name: "Deezer after Apple failure", status: http.StatusServiceUnavailable, deezerImage: "deezer.jpg", want: "deezer.jpg"},
		{name: "Apple error remains transient", status: http.StatusServiceUnavailable, wantErr: true},
		{name: "invalid artists response remains transient", status: http.StatusOK, body: `{"results":{"artists":{}}}`, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			apple := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/us/browse":
					fmt.Fprint(w, `<script src="/assets/index-test.js"></script>`)
				case "/assets/index-test.js":
					fmt.Fprint(w, token)
				case "/v1/catalog/us/search":
					if r.URL.Query().Get("types") != "artists" || r.URL.Query().Get("term") != "Meltt" {
						t.Error("unexpected artist search query")
					}
					w.WriteHeader(tt.status)
					fmt.Fprint(w, tt.body)
				default:
					http.NotFound(w, r)
				}
			})
			var deezerCalls atomic.Int32
			deezer := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
				deezerCalls.Add(1)
				var artists []DeezerArtist
				if tt.deezerImage != "" {
					artists = append(artists, DeezerArtist{Name: "Meltt", PictureXL: tt.deezerImage})
				}
				json.NewEncoder(w).Encode(DeezerArtistResponse{Data: artists})
			})
			previous := imgsrc
			imgsrc = ImageSource{appleMusicEnabled: true, appleMusicC: apple, deezerEnabled: true, deezerC: deezer}
			t.Cleanup(func() { imgsrc = previous })
			got, err := GetArtistImage(context.Background(), ArtistImageOpts{Aliases: []string{"Meltt"}})
			if got != tt.want || (err != nil) != tt.wantErr || errors.Is(err, ErrNotFound) {
				t.Fatalf("got %q, %v; want %q, error=%v", got, err, tt.want, tt.wantErr)
			}
			if tt.name == "Apple preferred" && deezerCalls.Load() != 0 {
				t.Error("Deezer called despite Apple match")
			}
		})
	}
}

func TestAppleMusicArtistAliasLookup(t *testing.T) {
	token := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(time.Hour))
	var searches []string
	client := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/us/browse":
			fmt.Fprint(w, `<script src="/assets/index-test.js"></script>`)
		case "/assets/index-test.js":
			fmt.Fprint(w, token)
		case "/v1/catalog/us/search":
			searches = append(searches, r.URL.Query().Get("term"))
			if r.URL.Query().Get("term") == "Known Alias" {
				fmt.Fprint(w, `{"results":{"artists":{"data":[{"attributes":{"name":"Known Alias","artwork":{"url":"https://is1.mzstatic.com/{w}x{h}.jpg","width":1200,"height":1200}}}]}}}`)
			} else {
				fmt.Fprint(w, `{"results":{}}`)
			}
		}
	})
	previous := imgsrc
	imgsrc = ImageSource{appleMusicEnabled: true, appleMusicC: client}
	t.Cleanup(func() { imgsrc = previous })
	got, err := GetArtistImage(context.Background(), ArtistImageOpts{Aliases: []string{"Unknown", "Known Alias"}})
	if err != nil || got != "https://is1.mzstatic.com/1200x1200.jpg" {
		t.Fatalf("got %q, %v", got, err)
	}
	if len(searches) != 2 || searches[0] != "Unknown" || searches[1] != "Known Alias" {
		t.Fatalf("searches = %v", searches)
	}
}

func TestAppleMusicAlbumMatching(t *testing.T) {
	const artwork = "https://is1-ssl.mzstatic.com/image/{w}x{h}bb.jpg"
	l := zerolog.Nop()
	tests := []struct {
		name    string
		albums  []appleMusicAlbum
		want    string
		wantErr bool
	}{
		{
			name:   "featured remix",
			albums: []appleMusicAlbum{appleTestAlbum("Die for a Man (feat. Lil Uzi Vert) [Galantis Remix] - Single", "Bebe Rexha", artwork)},
			want:   "https://is1-ssl.mzstatic.com/image/1200x1200bb.jpg",
		},
		{
			name: "exact title preferred",
			albums: []appleMusicAlbum{
				appleTestAlbum("Die for a Man (feat. Lil Uzi Vert) [Galantis Remix] - Single", "Bebe Rexha", artwork),
				appleTestAlbum("Die for a Man (Galantis Remix)", "Bebe Rexha", "https://is1.mzstatic.com/exact/{w}x{h}.jpg"),
			},
			want: "https://is1.mzstatic.com/exact/1200x1200.jpg",
		},
		{
			name: "wrong artist and remix",
			albums: []appleMusicAlbum{
				appleTestAlbum("Die for a Man (Galantis Remix)", "Another Artist", artwork),
				appleTestAlbum("Die for a Man (Other Remix)", "Bebe Rexha", artwork),
			},
		},
		{
			name:    "missing matching artwork is transient",
			albums:  []appleMusicAlbum{{Attributes: &appleMusicAlbumAttributes{Name: "Die for a Man (Galantis Remix)", ArtistName: "Bebe Rexha"}}},
			wantErr: true,
		},
		{
			name:    "invalid matching artwork is transient",
			albums:  []appleMusicAlbum{appleTestAlbum("Die for a Man (Galantis Remix)", "Bebe Rexha", "https://evil.example/{w}x{h}")},
			wantErr: true,
		},
		{
			name: "malformed entry does not hide a valid match",
			albums: []appleMusicAlbum{
				{},
				appleTestAlbum("Die for a Man (Galantis Remix)", "Bebe Rexha", artwork),
			},
			want: "https://is1-ssl.mzstatic.com/image/1200x1200bb.jpg",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := matchAppleMusicAlbum(&l, tt.albums, []string{"Bebe Rexha"}, []string{"Die for a Man (Galantis Remix)"}, false)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("got %q, %v; want %q, error=%v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestAppleMusicAlbumJointArtistCredits(t *testing.T) {
	const artwork = "https://is1.mzstatic.com/{w}x{h}.jpg"
	l := zerolog.Nop()
	for _, tt := range []struct {
		name, title, candidate, artist, want string
		targets                              []string
	}{
		{"joint album", "Her Loss", "Her Loss", "Drake & 21 Savage", "https://is1.mzstatic.com/1200x1200.jpg", []string{"Drake", "21 Savage"}},
		{"joint primary artist", "Her Loss", "Her Loss", "Drake & 21 Savage", "https://is1.mzstatic.com/1200x1200.jpg", []string{"21 Savage"}},
		{"comma first artist", "Album", "Album", "Pritam, Mustafa Zahid, Annie & Rafaqat Ali Khan", "https://is1.mzstatic.com/1200x1200.jpg", []string{"Pritam"}},
		{"comma middle artist", "Album", "Album", "Pritam, Mustafa Zahid, Annie & Rafaqat Ali Khan", "https://is1.mzstatic.com/1200x1200.jpg", []string{"Mustafa Zahid"}},
		{"comma before ampersand", "Album", "Album", "Pritam, Mustafa Zahid, Annie & Rafaqat Ali Khan", "https://is1.mzstatic.com/1200x1200.jpg", []string{"Annie"}},
		{"comma last artist", "Album", "Album", "Pritam, Mustafa Zahid, Annie & Rafaqat Ali Khan", "https://is1.mzstatic.com/1200x1200.jpg", []string{"Rafaqat Ali Khan"}},
		{"oxford comma", "Album", "Album", "Pritam, Mustafa Zahid, Annie, & Rafaqat Ali Khan", "https://is1.mzstatic.com/1200x1200.jpg", []string{"Annie"}},
		{"comma subgroup", "Album", "Album", "Pritam, Mustafa Zahid, Annie & Rafaqat Ali Khan", "https://is1.mzstatic.com/1200x1200.jpg", []string{"Pritam, Mustafa Zahid, Annie"}},
		{"no comma substring match", "Album", "Album", "Pritam, Mustafa Zahid, Annie & Rafaqat Ali Khan", "", []string{"Mustafa"}},
		{"comma without joint credit", "Album", "Album", "Surname, Firstname", "", []string{"Firstname"}},
		{"initials and aliases", "Baahubali Ost - Volume 3 (Original Motion Picture Soundtrack)", "Baahubali Ost - Volume 3 (Original Motion Picture Soundtrack)", "M.M. Keeravani & Traditional", "https://is1.mzstatic.com/1200x1200.jpg", []string{"M. M. Keeravaani", "M. M. Keeravani"}},
		{"single artist initials", "Album", "Album", "M.M. Keeravani", "https://is1.mzstatic.com/1200x1200.jpg", []string{"M. M. Keeravani"}},
		{"unrelated credits", "Her Loss", "Her Loss", "Other & Another", "", []string{"Drake"}},
		{"no substring match", "Her Loss", "Her Loss", "Drake Bell & Another", "", []string{"Drake"}},
		{"wrong album", "Her Loss", "Different album", "Drake & 21 Savage", "", []string{"Drake"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := matchAppleMusicAlbum(&l, []appleMusicAlbum{appleTestAlbum(tt.candidate, tt.artist, artwork)}, tt.targets, []string{tt.title}, false)
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestAppleMusicAlbumPrefersFullArtistCredit(t *testing.T) {
	l := zerolog.Nop()
	albums := []appleMusicAlbum{
		appleTestAlbum("Album", "Drake & 21 Savage", "https://is1.mzstatic.com/joint/{w}x{h}.jpg"),
		appleTestAlbum("Album", "Drake", "https://is1.mzstatic.com/exact/{w}x{h}.jpg"),
	}
	got, err := matchAppleMusicAlbum(&l, albums, []string{"Drake"}, []string{"Album"}, false)
	if err != nil || got != "https://is1.mzstatic.com/exact/1200x1200.jpg" {
		t.Fatalf("got %q, %v", got, err)
	}

	albums = []appleMusicAlbum{
		appleTestAlbum("Album", "Beyonce & Other", "https://is1.mzstatic.com/joint/{w}x{h}.jpg"),
		appleTestAlbum("Album", "Beyonce", "https://is1.mzstatic.com/full/{w}x{h}.jpg"),
	}
	got, err = matchAppleMusicAlbum(&l, albums, []string{"Beyoncé"}, []string{"Album"}, false)
	if err != nil || got != "https://is1.mzstatic.com/full/1200x1200.jpg" {
		t.Fatalf("normalized full credit: got %q, %v", got, err)
	}

	albums = []appleMusicAlbum{
		appleTestAlbum("Album [Remix]", "Drake", "https://is1.mzstatic.com/fallback/{w}x{h}.jpg"),
		appleTestAlbum("Album (Remix)", "Various Artists", "https://is1.mzstatic.com/exact/{w}x{h}.jpg"),
	}
	got, err = matchAppleMusicAlbum(&l, albums, []string{"Drake"}, []string{"Album (Remix)"}, true)
	if err != nil || got != "https://is1.mzstatic.com/exact/1200x1200.jpg" {
		t.Fatalf("exact title: got %q, %v", got, err)
	}
}

func TestAppleMusicDebugLogging(t *testing.T) {
	token := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(time.Hour))
	client := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/us/browse":
			fmt.Fprint(w, `<script src="/assets/index-test.js"></script>`)
		case "/assets/index-test.js":
			fmt.Fprint(w, token)
		case "/v1/catalog/us/search":
			fmt.Fprint(w, `{"results":{"albums":{"data":[`+
				`{"attributes":{"name":"Other","artistName":"Meltt"}},`+
				`{"attributes":{"name":"Pathways","artistName":"Wrong Artist"}},`+
				`{"attributes":{"name":"Pathways","artistName":"Meltt","artwork":{"url":"https://is1.mzstatic.com/{w}x{h}.jpg","width":1200,"height":1200}}}`+
				`]}}}`)
		}
	})
	var logs bytes.Buffer
	l := zerolog.New(&logs).Level(zerolog.DebugLevel)
	_, err := client.GetAlbumImage(logger.NewContext(&l), AlbumImageOpts{Artists: []string{"Meltt"}, Album: "Pathways"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"message":"Apple Music catalog response"`, `"status":200`,
		`"result_count":3`, `"reason":"title_mismatch"`, `"reason":"artist_mismatch"`,
		`"message":"Apple Music album matched"`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing log field %s in %s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), token) {
		t.Error("logs contain the bearer token")
	}
}

func TestAppleMusicInvalidCatalogResponses(t *testing.T) {
	token := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(time.Hour))
	for _, body := range []string{`{`, `{}`, `{"results":{"albums":{}}}`, strings.Repeat("x", maxResponseBodyBytes+1)} {
		t.Run(fmt.Sprintf("length_%d", len(body)), func(t *testing.T) {
			client := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/us/browse":
					fmt.Fprint(w, `<script src="/assets/index-test.js"></script>`)
				case "/assets/index-test.js":
					fmt.Fprint(w, token)
				case "/v1/catalog/us/search":
					fmt.Fprint(w, body)
				}
			})
			_, err := client.search(context.Background(), "song")
			if err == nil || errors.Is(err, ErrNotFound) {
				t.Fatalf("invalid response must yield a transient error, got %v", err)
			}
		})
	}
}

func TestAppleMusicProviderFallback(t *testing.T) {
	token := appleTestToken("WebPlayKid", "AMPWebPlay", time.Now().Add(time.Hour))
	for _, tt := range []struct {
		name        string
		status      int
		body        string
		deezerImage string
		want        string
		wantErr     bool
	}{
		{
			name:   "Apple preferred",
			status: http.StatusOK,
			body:   `{"results":{"albums":{"data":[{"attributes":{"name":"Pathways","artistName":"Meltt","artwork":{"url":"https://is1.mzstatic.com/apple/{w}x{h}.jpg","width":1200,"height":1200}}}]}}}`,
			want:   "https://is1.mzstatic.com/apple/1200x1200.jpg",
		},
		{name: "Deezer after no Apple match", status: http.StatusOK, body: `{"results":{}}`, deezerImage: "deezer.jpg", want: "deezer.jpg"},
		{name: "Deezer after Apple failure", status: http.StatusServiceUnavailable, deezerImage: "deezer.jpg", want: "deezer.jpg"},
		{name: "Apple error remains transient", status: http.StatusServiceUnavailable, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			apple := appleTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/us/browse":
					fmt.Fprint(w, `<script src="/assets/index-test.js"></script>`)
				case "/assets/index-test.js":
					fmt.Fprint(w, token)
				case "/v1/catalog/us/search":
					w.WriteHeader(tt.status)
					fmt.Fprint(w, tt.body)
				}
			})
			var deezerCalls atomic.Int32
			deezer := newTestDeezerClient(t, func(w http.ResponseWriter, r *http.Request) {
				deezerCalls.Add(1)
				var albums []DeezerAlbum
				if tt.deezerImage != "" {
					albums = append(albums, testAlbum("Pathways", "Meltt", tt.deezerImage))
				}
				json.NewEncoder(w).Encode(DeezerAlbumResponse{Data: albums})
			})
			previous := imgsrc
			imgsrc = ImageSource{appleMusicEnabled: true, appleMusicC: apple, deezerEnabled: true, deezerC: deezer}
			t.Cleanup(func() { imgsrc = previous })
			got, err := GetAlbumImage(context.Background(), AlbumImageOpts{Artists: []string{"Meltt"}, Album: "Pathways"})
			if got != tt.want || (err != nil) != tt.wantErr || errors.Is(err, ErrNotFound) {
				t.Fatalf("got %q, %v; want %q, error=%v", got, err, tt.want, tt.wantErr)
			}
			if tt.name == "Apple preferred" && deezerCalls.Load() != 0 {
				t.Error("Deezer called despite Apple match")
			}
		})
	}
}
