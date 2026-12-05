package main

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andybalholm/brotli"
)

type igAnswer struct {
	status      int
	body        string
	contentType string
}

type fakeIG struct {
	t                              *testing.T
	gql, lite                      string
	gqlDelay                       time.Duration
	ruling, oembed, og, embed, api igAnswer
	calls                          sync.Map
}

func (f *fakeIG) count(source string) int32 {
	c, _ := f.calls.LoadOrStore(source, new(atomic.Int32))
	return c.(*atomic.Int32).Load()
}

func (f *fakeIG) pool() *SessionPool {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		source, answer := "", igAnswer{}
		switch {
		case strings.Contains(r.URL.Path, "get_ruling_for_content"):
			source, answer = "ruling", f.ruling
		case r.URL.Path == "/api/v1/oembed/":
			source, answer = "oembed", f.oembed
		case strings.Contains(r.Header.Get("X-FB-Friendly-Name"), "OwnerToTimeline"):
			source, answer = "lite", igAnswer{status: 200, body: cmp.Or(f.lite, liteEmpty)}
		case strings.Contains(r.Header.Get("X-FB-Friendly-Name"), "PostRootContent"):
			time.Sleep(f.gqlDelay)
			source, answer = "gql", igAnswer{status: 200, body: f.gql}
		case r.URL.Path == "/api/graphql/":
			source, answer = "api", f.api
		case strings.Contains(r.URL.Path, "/embed/"):
			source, answer = "embed", f.embed
		case r.URL.Path == "/p/ABC123/":
			source, answer = "og", f.og
		}
		c, _ := f.calls.LoadOrStore(source, new(atomic.Int32))
		c.(*atomic.Int32).Add(1)
		if answer.status == 0 {
			f.t.Errorf("unexpected %s request %s", source, r.URL)
			answer.status = http.StatusInternalServerError
		}
		var headers http.Header
		if answer.contentType != "" {
			headers = http.Header{"Content-Type": {answer.contentType}}
		}
		return mediaTestResponse(r, answer.status, headers, []byte(answer.body)), nil
	})}
	return &SessionPool{sessions: []*Session{{name: "us-1", client: client}, {name: "us-2", client: client}, {name: "us-3", client: client}}}
}

const (
	liteEmpty     = `{"data":{"xdt_get_owner_to_timeline_media_logged_out":{"edges":[]}}}`
	gqlHidden     = `{"data":{"xig_polaris_media":null}}`
	gqlFull       = `{"data":{"xig_polaris_media":{"if_not_gated_logged_out":{"code":"ABC123","user":{"username":"instagram"},"image_versions2":{"candidates":[{"url":"https://scontent.cdninstagram.com/image.jpg"}]},"media_type":1}}}}`
	gateTitle12   = "People under 20 can't see this content"
	oembedGate3   = `{"status":"fail","message":"geoblock_required","gating_type_thrift":3,"title":"Gated","description":"d"}`
	oembedGate12  = `{"status":"fail","message":"geoblock_required","gating_type_thrift":12,"title":"` + gateTitle12 + `","description":"d"}`
	oembedPublic  = `{"author_name":"instagram","thumbnail_url":"https://scontent.cdninstagram.com/image.jpg","thumbnail_width":640,"thumbnail_height":640,"title":"cap"}`
	notFoundBody  = `{"message":"Media cannot be found","status":"fail"}`
	rulingOK      = `{"status":"ok"}`
	helperNoPost  = "external helper found no post"
	helperPostURL = "https://scontent.cdninstagram.com/x.jpg"
)

var (
	rulingGone = igAnswer{status: http.StatusNotFound, body: notFoundBody, contentType: "application/json"}
	ogNone     = igAnswer{status: 200, body: "<html>no tags</html>"}
	oembedGone = igAnswer{status: http.StatusNotFound, body: "No Media Match", contentType: "text/html; charset=utf-8"}
)

func setHelper(t *testing.T, fn func(context.Context, string) (Post, *AppError)) *atomic.Int32 {
	previous := externalHelperPostImpl
	t.Cleanup(func() { externalHelperPostImpl = previous })
	var calls atomic.Int32
	externalHelperPostImpl = func(_ *App, ctx context.Context, key string) (Post, *AppError) {
		calls.Add(1)
		return fn(ctx, key)
	}
	return &calls
}

func helperPost(key string) Post {
	return Post{Shortcode: key, Username: "instagram", Attachments: []Attachment{{Kind: "image", URL: helperPostURL}}}
}

func TestAccountAgeGateGoesToHelper(t *testing.T) {
	helpers := setHelper(t, func(_ context.Context, key string) (Post, *AppError) {
		time.Sleep(300 * time.Millisecond)
		return helperPost(key), nil
	})
	synctest.Test(t, func(t *testing.T) {
		f := &fakeIG{t: t, gql: gqlHidden, ruling: igAnswer{status: 200, body: rulingOK}, oembed: igAnswer{status: 400, body: oembedGate12}}
		a := newApp(Config{}, f.pool(), offloadSigner{})
		started := time.Now()
		post, err := a.getPost(context.Background(), "ABC123", nil)
		if err != nil || post.Username != "instagram" || time.Since(started) != 300*time.Millisecond {
			t.Fatalf("getPost = %+v, %v after %s; want the helper's post", post, err, time.Since(started))
		}
		if helpers.Load() != 1 || f.count("ruling") != 0 || f.count("oembed") != 1 || f.count("embed") != 0 || f.count("og") != 0 {
			t.Fatalf("helper=%d ruling=%d oEmbed=%d embed=%d", helpers.Load(), f.count("ruling"), f.count("oembed"), f.count("embed"))
		}
	})
}

func TestGoneNeedsRulingOembedAndPageToAgree(t *testing.T) {
	t.Run("all gone", func(t *testing.T) {
		helpers := setHelper(t, func(_ context.Context, key string) (Post, *AppError) { return helperPost(key), nil })
		synctest.Test(t, func(t *testing.T) {
			f := &fakeIG{t: t, gql: gqlHidden, ruling: rulingGone, oembed: oembedGone, og: ogNone}
			a := newApp(Config{}, f.pool(), offloadSigner{})
			started := time.Now()
			if _, err := a.getPost(context.Background(), "ABC123", nil); err == nil || err.Code != errorCodeMediaNotFound || time.Since(started) != 0 {
				t.Fatalf("getPost err = %v after %s; want media_not_found at once", err, time.Since(started))
			}
			if helpers.Load() != 0 {
				t.Fatal("a gone post went to the helper")
			}
			asked := f.count("lite") + f.count("gql") + f.count("oembed")
			time.Sleep(2 * permanentErrorCacheSeconds * time.Second)
			if _, err := a.getPost(context.Background(), "ABC123", nil); err == nil || err.Code != errorCodeMediaNotFound || f.count("lite")+f.count("gql")+f.count("oembed") != asked {
				t.Fatalf("second look = %v after %d more requests; want the remembered verdict", err, f.count("lite")+f.count("gql")+f.count("oembed")-asked)
			}
		})
	})
	t.Run("gone while helper paused or disabled", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			helper func(context.Context, string) (Post, *AppError)
		}{
			{"helper paused", func(context.Context, string) (Post, *AppError) {
				return Post{}, ephemeralErr(http.StatusBadGateway, errorCodeCaptchaRequired, "external helper paused: captcha")
			}},
			{"helper disabled", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.helper != nil {
					setHelper(t, tc.helper)
				} else {
					prev := externalHelperPostImpl
					externalHelperPostImpl = nil
					t.Cleanup(func() { externalHelperPostImpl = prev })
				}
				synctest.Test(t, func(t *testing.T) {
					f := &fakeIG{t: t, gql: gqlHidden, ruling: rulingGone, oembed: oembedGone, og: ogNone}
					a := newApp(Config{}, f.pool(), offloadSigner{})
					if _, err := a.getPost(context.Background(), "ABC123", nil); err == nil || err.Code != errorCodeMediaNotFound || err.Status != http.StatusNotFound {
						t.Fatalf("getPost err = %#v; want 404 media_not_found", err)
					}
					if f.count("ruling") != 1 || f.count("oembed") != 1 {
						t.Fatalf("ruling=%d oEmbed=%d; want 1 each", f.count("ruling"), f.count("oembed"))
					}
				})
			})
		}
	})
	t.Run("the page did not answer", func(t *testing.T) {
		helpers := setHelper(t, func(_ context.Context, key string) (Post, *AppError) { return helperPost(key), nil })
		synctest.Test(t, func(t *testing.T) {
			f := &fakeIG{t: t, gql: gqlHidden, ruling: rulingGone, oembed: oembedGone, og: igAnswer{status: http.StatusBadGateway}}
			a := newApp(Config{}, f.pool(), offloadSigner{})
			if _, err := a.getPost(context.Background(), "ABC123", nil); err == nil || !isTransient(err.Code) || helpers.Load() != 0 {
				t.Fatalf("getPost err = %v, helpers=%d; two of three signals settle nothing and ask no helper", err, helpers.Load())
			}
		})
	})
	t.Run("ruling and oEmbed gone, the page still shows it", func(t *testing.T) {
		helpers := setHelper(t, func(_ context.Context, key string) (Post, *AppError) { return helperPost(key), nil })
		synctest.Test(t, func(t *testing.T) {
			f := &fakeIG{t: t, gql: gqlHidden, ruling: rulingGone, oembed: oembedGone, og: igAnswer{status: 200, body: ogTestPage("ABC123")}}
			a := newApp(Config{}, f.pool(), offloadSigner{})
			post, err := a.getPost(context.Background(), "ABC123", nil)
			if err != nil || !post.Partial || post.Username != "metaglasses" || helpers.Load() != 0 {
				t.Fatalf("getPost = %+v, %v, helpers=%d; want the Open Graph card and no helper", post, err, helpers.Load())
			}
		})
	})
	t.Run("oEmbed gone, ruling knows the post", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			helper func(context.Context, string) (Post, *AppError)
			code   string
		}{
			{"helper has it", func(_ context.Context, key string) (Post, *AppError) { return helperPost(key), nil }, ""},
			{"helper finds no post", func(context.Context, string) (Post, *AppError) {
				return Post{}, igErr(http.StatusNotFound, errorCodeUpstream, helperNoPost)
			}, errorCodeMediaNotFound},
			{"helper paused", func(context.Context, string) (Post, *AppError) {
				return Post{}, ephemeralErr(http.StatusBadGateway, errorCodeCaptchaRequired, "external helper paused: captcha")
			}, errorCodeGraphQL},
		} {
			t.Run(tc.name, func(t *testing.T) {
				helpers := setHelper(t, tc.helper)
				synctest.Test(t, func(t *testing.T) {
					f := &fakeIG{t: t, gql: gqlHidden, ruling: igAnswer{status: 200, body: rulingOK}, oembed: oembedGone, og: ogNone}
					a := newApp(Config{}, f.pool(), offloadSigner{})
					post, err := a.getPost(context.Background(), "ABC123", nil)
					if helpers.Load() != 1 || (tc.code == "") != (err == nil) || err != nil && err.Code != tc.code || err == nil && post.Partial {
						t.Fatalf("getPost = %+v, %v, helpers=%d; want code %q after one helper call", post, err, helpers.Load(), tc.code)
					}
				})
			})
		}
	})
	t.Run("ruling gone, oEmbed age gate", func(t *testing.T) {
		setHelper(t, func(context.Context, string) (Post, *AppError) {
			return Post{}, igErr(http.StatusNotFound, errorCodeUpstream, helperNoPost)
		})
		synctest.Test(t, func(t *testing.T) {
			f := &fakeIG{t: t, gql: gqlHidden, ruling: rulingGone, oembed: igAnswer{status: 400, body: oembedGate12}}
			a := newApp(Config{}, f.pool(), offloadSigner{})
			if _, err := a.getPost(context.Background(), "ABC123", nil); err == nil || err.Code != errorCodeRestricted || err.CardTitle != gateTitle12 {
				t.Fatalf("getPost err = %#v; the ruling's 404 must not hide an age gate", err)
			}
		})
	})
}

func TestGraphQLGatingRulingSkipsOembed(t *testing.T) {
	t.Run("DC gating_ruling skips oembed", func(t *testing.T) {
		setHelper(t, func(context.Context, string) (Post, *AppError) {
			return Post{}, igErr(http.StatusNotFound, errorCodeUpstream, helperNoPost)
		})
		synctest.Test(t, func(t *testing.T) {
			gqlGated := `{"data":{"xig_polaris_media":{"pk":"1","if_not_gated_logged_out":null,"gating_ruling":{"gating_type":3,"title":"Gate Title","description":"Gate Desc"}}}}`
			f := &fakeIG{t: t, gql: gqlGated, og: igAnswer{status: 200, body: ogTestPage("ABC123")}}
			a := newApp(Config{}, f.pool(), offloadSigner{})
			post, err := a.getPost(context.Background(), "ABC123", nil)
			if err != nil || !post.Partial || f.count("og") != 1 || f.count("oembed") != 0 {
				t.Fatalf("DC age gate = %+v, %v, og=%d oembed=%d; want OG partial without oembed", post, err, f.count("og"), f.count("oembed"))
			}
		})
	})

	t.Run("IPv6 type 2 cross-checks US oembed when DC GraphQL throttles", func(t *testing.T) {
		setHelper(t, func(context.Context, string) (Post, *AppError) {
			return Post{}, igErr(http.StatusNotFound, errorCodeUpstream, helperNoPost)
		})
		synctest.Test(t, func(t *testing.T) {
			gqlGeo := `{"data":{"xig_polaris_media":{"pk":"1","if_not_gated_logged_out":null,"gating_ruling":{"gating_type":2,"title":"Region Block","description":"d"}}}}`
			f := &fakeIG{t: t, gql: `{"errors":[{"code":1675004,"message":"Rate limit exceeded"}]}`, oembed: igAnswer{status: 200, body: oembedPublic}}
			v6 := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.Header.Get("X-FB-Friendly-Name"), "PostRootContent") {
					return mediaTestResponse(r, 200, nil, []byte(gqlGeo)), nil
				}
				return mediaTestResponse(r, 200, nil, []byte("<html>no og</html>")), nil
			})}
			usage := newEgressUsage(egressPoolSize)
			a := newApp(Config{EgressPercent: 100}, f.pool(), offloadSigner{})
			a.v6 = &SessionPool{addrs: newEgressAddrs(egressPoolSize, usage), sessions: []*Session{{name: "v6-1", addr: 0, client: v6}}}
			a.v6Pages = &SessionPool{addrs: newEgressAddrs(egressPoolSize, usage), sessions: []*Session{{name: "v6p-1", addr: 1, client: v6}}}
			post, err := a.getPost(context.Background(), "ABC123", nil)
			if err != nil || !post.Partial || post.Username != "instagram" || f.count("oembed") != 1 || f.count("gql") != 1 {
				t.Fatalf("IPv6 geo gate = %+v, %v, oembed=%d dcGQL=%d; want oEmbed partial", post, err, f.count("oembed"), f.count("gql"))
			}
			if e, ok := a.posts.localGet("ABC123"); !ok || time.Until(e.expiresAt) > time.Duration(transientErrorCacheSeconds+1)*time.Second {
				t.Fatalf("oembed partial TTL = %v, want <= %ds", time.Until(e.expiresAt), transientErrorCacheSeconds)
			}
		})
	})

	t.Run("IPv6 type 2 serves US oembed at deadline instead of premature 451", func(t *testing.T) {
		setHelper(t, func(ctx context.Context, _ string) (Post, *AppError) {
			<-ctx.Done()
			return Post{}, contextAppError(ctx)
		})
		synctest.Test(t, func(t *testing.T) {
			gqlGeo := `{"data":{"xig_polaris_media":{"pk":"1","if_not_gated_logged_out":null,"gating_ruling":{"gating_type":2,"title":"Region Block","description":"d"}}}}`
			f := &fakeIG{t: t, gql: gqlFull, gqlDelay: 2200 * time.Millisecond, oembed: igAnswer{status: 200, body: oembedPublic}}
			v6 := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return mediaTestResponse(r, 200, nil, []byte(gqlGeo)), nil
			})}
			a := newApp(Config{EgressPercent: 100}, f.pool(), offloadSigner{})
			a.v6 = &SessionPool{addrs: newEgressAddrs(egressPoolSize, nil), sessions: []*Session{{name: "v6-1", addr: 0, client: v6}}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			post, err := a.getPost(ctx, "ABC123", nil)
			if err != nil || !post.Partial || post.Username != "instagram" {
				t.Fatalf("deadline getPost = %+v, %v; want oEmbed partial instead of 451", post, err)
			}
			time.Sleep(time.Second)
			synctest.Wait()
		})
	})
}

func TestGateVerdictTTLDependsOnHelper(t *testing.T) {
	for _, tc := range []struct {
		name      string
		helperErr *AppError
		code      string
		ttl       time.Duration
	}{
		{"helper paused", ephemeralErr(http.StatusBadGateway, errorCodeCaptchaRequired, "external helper paused: verification failed"), errorCodeUpstream, transientErrorCacheSeconds * time.Second},
		{"helper found no post", igErr(http.StatusNotFound, errorCodeUpstream, helperNoPost), errorCodeRestricted, permanentErrorCacheSeconds * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHelper(t, func(context.Context, string) (Post, *AppError) { return Post{}, tc.helperErr })
			synctest.Test(t, func(t *testing.T) {
				f := &fakeIG{t: t, gql: gqlHidden, ruling: igAnswer{status: 200, body: rulingOK}, oembed: igAnswer{status: 400, body: oembedGate12}}
				a := newApp(Config{}, f.pool(), offloadSigner{})
				_, err := a.getPost(context.Background(), "ABC123", nil)
				if err == nil || err.Code != tc.code || err.CardCode != errorCodeRestricted || err.CardTitle != gateTitle12 {
					t.Fatalf("getPost error = %#v, want code %s with the gate card", err, tc.code)
				}
				if entry, ok := a.posts.localGet("ABC123"); !ok || time.Until(entry.expiresAt) != tc.ttl {
					t.Fatalf("cached verdict TTL wrong, want %s", tc.ttl)
				}
				if f.count("og") != 0 {
					t.Fatal("an account age gate has no Open Graph tags to fetch")
				}
			})
		})
	}
}

func TestPostLevelGateGetsOGCard(t *testing.T) {
	helpers := setHelper(t, func(_ context.Context, key string) (Post, *AppError) { return helperPost(key), nil })
	synctest.Test(t, func(t *testing.T) {
		f := &fakeIG{t: t, gql: gqlHidden, ruling: igAnswer{status: 200, body: rulingOK}, oembed: igAnswer{status: 400, body: oembedGate3}, og: igAnswer{status: 200, body: ogTestPage("ABC123")}}
		store := newTestStore(t)
		a := newApp(Config{Store: store}, f.pool(), offloadSigner{})
		for n := range 2 {
			post, err := a.getPost(context.Background(), "ABC123", nil)
			if err != nil || !post.Partial || post.Username != "metaglasses" || post.Caption != "Nova. Sage." {
				t.Fatalf("getPost #%d = %+v, %v; want the partial post", n, post, err)
			}
		}
		if f.count("og") != 1 || helpers.Load() != 0 {
			t.Fatalf("og pages=%d helpers=%d; want one page and no helper", f.count("og"), helpers.Load())
		}
		if entry, ok := a.posts.localGet("ABC123"); !ok || time.Until(entry.expiresAt) != partialReuseTTL {
			t.Fatalf("partial post cached=%v, want TTL %s", ok, partialReuseTTL)
		}
		synctest.Wait()
		var writes int
		if err := store.state.QueryRow("SELECT COUNT(*) FROM models").Scan(&writes); err != nil || writes != 0 {
			t.Fatalf("persistent writes=%d, %v; partial posts stay out of SQLite", writes, err)
		}
	})
}

func TestPostLevelGateWithoutTagsGoesToHelper(t *testing.T) {
	helpers := setHelper(t, func(_ context.Context, key string) (Post, *AppError) { return helperPost(key), nil })
	synctest.Test(t, func(t *testing.T) {
		f := &fakeIG{t: t, gql: gqlHidden, oembed: igAnswer{status: 400, body: oembedGate3}, og: ogNone}
		a := newApp(Config{}, f.pool(), offloadSigner{})
		post, err := a.getPost(context.Background(), "ABC123", nil)
		if err != nil || post.Partial || helpers.Load() != 1 || f.count("og") != 1 {
			t.Fatalf("getPost = %+v, %v, helpers=%d og=%d; want the helper's post after the empty page", post, err, helpers.Load(), f.count("og"))
		}
	})
}

func TestEmbedHedgeAsksOembedFirst(t *testing.T) {
	for _, tc := range []struct {
		name   string
		oembed igAnswer
		embeds int32
	}{
		{"public", igAnswer{status: 200, body: oembedPublic}, 1},
		{"account age gate", igAnswer{status: 400, body: oembedGate12}, 0},
		{"gone", oembedGone, 0},
		{"embedding turned off", igAnswer{status: http.StatusForbidden, body: "{}"}, 0},
		{"no verdict", igAnswer{status: 200, body: `{"status":"fail"}`}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHelper(t, func(_ context.Context, key string) (Post, *AppError) { return helperPost(key), nil })
			synctest.Test(t, func(t *testing.T) {
				f := &fakeIG{t: t, gql: gqlFull, gqlDelay: postHedgeDelay + 200*time.Millisecond, oembed: tc.oembed, embed: igAnswer{status: 200, body: "<html>not an embed</html>"}}
				a := newApp(Config{}, f.pool(), offloadSigner{})
				post, err := a.getPost(context.Background(), "ABC123", nil)
				if err != nil || post.Partial || f.count("embed") != tc.embeds || f.count("oembed") != 1 {
					t.Fatalf("getPost = %+v, %v, embed=%d oEmbed=%d; want GraphQL's post and %d embed fetches", post, err, f.count("embed"), f.count("oembed"), tc.embeds)
				}
			})
		})
	}
}

func TestPublicOembedCardSkipsHelper(t *testing.T) {
	helpers := setHelper(t, func(_ context.Context, key string) (Post, *AppError) { return helperPost(key), nil })
	synctest.Test(t, func(t *testing.T) {
		f := &fakeIG{t: t, gql: gqlHidden, ruling: igAnswer{status: 200, body: rulingOK}, oembed: igAnswer{status: 200, body: oembedPublic}}
		a := newApp(Config{}, f.pool(), offloadSigner{})
		post, err := a.getPost(context.Background(), "ABC123", nil)
		if err != nil || post.Username != "instagram" || len(post.Attachments) != 1 || post.Attachments[0].URL != "https://scontent.cdninstagram.com/image.jpg" {
			t.Fatalf("getPost = %+v, %v; want oEmbed's thumbnail card", post, err)
		}
		if helpers.Load() != 0 {
			t.Fatal("a post oEmbed can show went to the helper")
		}
	})
}

func TestRenderDeadlineServesGateThenHelperPost(t *testing.T) {
	const helperDelay = 6 * time.Second
	setHelper(t, func(_ context.Context, key string) (Post, *AppError) {
		time.Sleep(helperDelay)
		return Post{Shortcode: key, Username: "metaglasses", Caption: "full",
			Attachments: []Attachment{{Kind: "video", URL: "https://scontent.cdninstagram.com/v.mp4", Thumbnail: "https://scontent.cdninstagram.com/t.jpg"}}}, nil
	})
	synctest.Test(t, func(t *testing.T) {
		f := &fakeIG{t: t, gql: gqlHidden, oembed: igAnswer{status: 400, body: oembedGate12}}
		a := newApp(Config{}, f.pool(), mustOffloadSigner(testOffloadSigningKeys))
		ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
		defer cancel()
		started := time.Now()
		card := serveApp(t, a, publicRequest("GET", "/p/ABC123/").WithContext(ctx))
		if time.Since(started) != requestTimeout || !strings.Contains(string(card.body), "People under 20") {
			t.Errorf("the deadline should show the gate notice: %d after %s %s", card.originStatus, time.Since(started), card.body)
		}
		time.Sleep(helperDelay)
		synctest.Wait()
		if res := serveApp(t, a, publicRequest("GET", "/p/ABC123/")); res.originStatus != 0 || !strings.Contains(string(res.body), "og:video") {
			t.Fatalf("the helper's full post did not replace the deadline answer: %d", res.originStatus)
		}
	})
}

// Failures that say nothing about the exit IP, so no session rotates away
// from the fake transport between the two flights.
func TestFailedSourcesFallBackThenCache(t *testing.T) {
	helpers := setHelper(t, func(context.Context, string) (Post, *AppError) {
		return Post{}, igErr(http.StatusBadGateway, errorCodeUpstream, "external helper post unparseable")
	})
	synctest.Test(t, func(t *testing.T) {
		f := &fakeIG{t: t, gql: `{"data":{}}`, embed: igAnswer{status: 200, body: "<html>not an embed</html>"}, oembed: igAnswer{status: 200, body: `{"status":"fail"}`}}
		a := newApp(Config{}, f.pool(), offloadSigner{})
		for range 2 {
			if _, err := a.getPost(context.Background(), "ABC123", nil); err == nil || isTransient(err.Code) == false {
				t.Fatalf("final failure = %#v; want a transient error", err)
			}
		}
		if entry, ok := a.posts.localGet("ABC123"); !ok || time.Until(entry.expiresAt) != transientErrorCacheSeconds*time.Second {
			t.Fatal("transient failure should have the short error TTL")
		}
		if f.count("gql") != 1 || f.count("embed") != 1 || helpers.Load() != 0 || f.count("oembed") != 1 {
			t.Fatalf("GraphQL=%d embed=%d helper=%d oEmbed=%d; want one of each and no helper", f.count("gql"), f.count("embed"), helpers.Load(), f.count("oembed"))
		}
		time.Sleep(transientErrorCacheSeconds * time.Second)
		_, _ = a.getPost(context.Background(), "ABC123", nil)
		if f.count("gql") != 2 || helpers.Load() != 0 {
			t.Fatalf("transient failure did not retry after the short TTL: GraphQL=%d helper=%d embed=%d oEmbed=%d", f.count("gql"), helpers.Load(), f.count("embed"), f.count("oembed"))
		}
	})
}

type unreadResponseBody struct {
	reads  int
	closed bool
}

func (b *unreadResponseBody) Read([]byte) (int, error) { b.reads++; return 0, io.EOF }
func (b *unreadResponseBody) Close() error             { b.closed = true; return nil }

func TestJSONRejectsHTMLAndRedirect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		kind   string
	}{
		{"html", 200, "text/html; charset=utf-8"},
		{"xhtml", 200, "application/xhtml+xml"},
		{"forbidden_html", 403, "text/html"},
		{"login_redirect", 302, "text/html"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, redirects := 0, 0
			body := &unreadResponseBody{}
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { redirects++; return nil }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": []string{tc.kind}, "Location": []string{instagramOrigin + "/accounts/login/"}}, Body: body, Request: r}, nil
			})}
			status, _, err := fetchRequest(context.Background(), client, webLoggedOutSpec("ABC123"))
			if status != tc.status || err == nil || calls != 1 || redirects != 0 || (tc.status == 302) != (body.reads == 0) || !body.closed {
				t.Fatalf("status=%d err=%v calls=%d redirects=%d reads=%d closed=%t", status, err, calls, redirects, body.reads, body.closed)
			}
			if err := client.CheckRedirect(nil, nil); err != nil || redirects != 1 {
				t.Fatal("shared client's redirect policy was changed")
			}
		})
	}
}

func TestHTMLSourceStillFollowsRedirect(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return mediaTestResponse(r, 302, http.Header{"Location": []string{"https://example.com/page"}}, nil), nil
		}
		return mediaTestResponse(r, 200, http.Header{"Content-Type": []string{"text/html"}}, []byte("<html>page</html>")), nil
	})}
	_, body, err := fetchRequest(context.Background(), client, fetchSpec{method: http.MethodGet, url: "https://example.com/start", interpret: statusOnly})
	if err != nil || body != "<html>page</html>" || calls != 2 {
		t.Fatal("HTML source redirect/response behavior changed")
	}
}

func compressedResponse(t *testing.T, encoding string, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var w io.WriteCloser
	switch encoding {
	case "gzip":
		w = gzip.NewWriter(&buf)
	case "br":
		w = brotli.NewWriter(&buf)
	default:
		return raw
	}
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFetchRequestCompression(t *testing.T) {
	const raw = `{"data":{"ok":true}}`
	for _, encoding := range []string{"", "identity", "gzip", "br"} {
		t.Run(encoding, func(t *testing.T) {
			wire := compressedResponse(t, encoding, []byte(raw))
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Accept-Encoding") != "br, gzip" {
					t.Error("missing compression negotiation")
				}
				return mediaTestResponse(r, 200, http.Header{"Content-Encoding": []string{encoding}, "Content-Type": []string{"text/javascript; charset=utf-8"}}, wire), nil
			})}
			_, body, err := fetchRequest(context.Background(), client, webLoggedOutSpec("ABC123"))
			if err != nil || body != raw {
				t.Fatalf("decoded response = %q, %v", body, err)
			}
		})
	}
	t.Run("already_decompressed", func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp := mediaTestResponse(r, 200, nil, []byte(raw))
			resp.Uncompressed = true
			return resp, nil
		})}
		_, body, err := fetchRequest(context.Background(), client, webLoggedOutSpec("ABC123"))
		if err != nil || body != raw {
			t.Fatal("already-decompressed response was decoded again")
		}
	})
}

func TestFetchRequestCompressedBodyLimits(t *testing.T) {
	for _, encoding := range []string{"gzip", "br"} {
		t.Run(encoding, func(t *testing.T) {
			wire := compressedResponse(t, encoding, []byte(strings.Repeat("x", maxResponseBytes+1)))
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return mediaTestResponse(r, 200, http.Header{"Content-Encoding": []string{encoding}}, wire), nil
			})}
			_, _, err := fetchRequest(context.Background(), client, webLoggedOutSpec("ABC123"))
			if err == nil || !strings.Contains(err.PublicMessage, "too large") {
				t.Fatal("decoded body limit was not enforced")
			}
			_, body, err := fetchRequest(context.Background(), client, fetchSpec{method: http.MethodGet, url: "https://example.com/", interpret: statusOnly, maxBytes: maxResponseBytes})
			if err != nil || len(body) != maxResponseBytes {
				t.Fatalf("cut body = %d bytes, %v", len(body), err)
			}
		})
	}
}

func TestProfileUsesRootContentAndPosts(t *testing.T) {
	const root = `{"data":{"xig_user_by_username":{"username":"instagram","biography":"bio","follower_count":5,"profile_pic_url":"https://scontent.cdninstagram.com/a.jpg"}}}`
	const posts = `{"data":{"xig_user_by_username":{"polaris_ordered_timeline_connection":{"edges":[{"node":{"display_uri":"https://scontent.cdninstagram.com/1.jpg"}}]}}}}`
	embed := wrapEmbed(`{"context":{"username":"instagram","posts_count":42,"followers_count":4,"profile_pic_url":"https://scontent.cdninstagram.com/e.jpg"}}`)
	for _, tc := range []struct {
		name       string
		root       string
		postsDelay time.Duration
		want       Profile
		thumbs     int
		embed      bool
	}{
		{"posts in time", root, 300 * time.Millisecond, Profile{Biography: "bio", FollowerCount: 5, MediaCount: unknownCount}, 1, false},
		{"posts too slow", root, 2 * time.Second, Profile{Biography: "bio", FollowerCount: 5, MediaCount: unknownCount}, 0, false},
		{"RootContent drifted", `{"data":{}}`, 0, Profile{FollowerCount: 4, MediaCount: 42}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var embeds atomic.Int32
				client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/graphql/" {
						if body, _ := io.ReadAll(r.Body); r.URL.Host != "i.instagram.com" || strings.Contains(string(body), "lsd=") {
							t.Errorf("profile query to %s with %q; want the lean form on i.", r.URL.Host, body)
						}
						if r.Header.Get("X-FB-Friendly-Name") == "PolarisLoggedOutDesktopWWWProfilePostsTabContentQuery" {
							time.Sleep(tc.postsDelay)
							return mediaTestResponse(r, 200, nil, []byte(posts)), nil
						}
						return mediaTestResponse(r, 200, nil, []byte(tc.root)), nil
					}
					embeds.Add(1)
					return mediaTestResponse(r, 200, nil, []byte(embed)), nil
				})}
				a := newApp(Config{}, &SessionPool{sessions: []*Session{{name: "us-1", client: client}}}, offloadSigner{})
				p, err := a.getProfile(context.Background(), "instagram", nil)
				if err != nil || p.Biography != tc.want.Biography || p.FollowerCount != tc.want.FollowerCount || p.MediaCount != tc.want.MediaCount {
					t.Fatalf("profile = %+v, %v; want %+v", p, err, tc.want)
				}
				if !tc.embed && len(p.RecentMedia) != tc.thumbs {
					t.Fatalf("thumbnails = %d, want %d", len(p.RecentMedia), tc.thumbs)
				}
				if (embeds.Load() > 0) != tc.embed {
					t.Fatalf("embed calls = %d; the embed only stands in for RootContent", embeds.Load())
				}
				time.Sleep(tc.postsDelay)
			})
		})
	}
	t.Run("cancels posts fetch on 404 and private profile", func(t *testing.T) {
		for _, tc := range []struct {
			name, root string
			wantErr    bool
		}{
			{"missing", `{"data":{"xig_user_by_username":null}}`, true},
			{"private", `{"data":{"xig_user_by_username":{"username":"instagram","is_private":true,"follower_count":5}}}`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					postsCanceled := make(chan struct{})
					client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Header.Get("X-FB-Friendly-Name") == "PolarisLoggedOutDesktopWWWProfilePostsTabContentQuery" {
							<-r.Context().Done()
							close(postsCanceled)
							return nil, r.Context().Err()
						}
						return mediaTestResponse(r, 200, nil, []byte(tc.root)), nil
					})}
					a := newApp(Config{}, &SessionPool{sessions: []*Session{{name: "us-1", client: client}}}, offloadSigner{})
					_, err := a.getProfile(context.Background(), "instagram", nil)
					if (err != nil) != tc.wantErr {
						t.Fatalf("getProfile err = %v, wantErr=%v", err, tc.wantErr)
					}
					synctest.Wait()
					select {
					case <-postsCanceled:
					default:
						t.Fatal("profile_posts request was not canceled")
					}
				})
			})
		}
	})
}

func TestCachePolicyUsesSuccessfulSource(t *testing.T) {
	profileEmbed := wrapEmbed(`{"context":{"username":"instagram","profile_pic_url":"https://scontent.cdninstagram.com/avatar.jpg"}}`)
	for _, tc := range []struct {
		name    string
		f       *fakeIG
		persist bool
	}{
		{"post_graphql", &fakeIG{gql: gqlFull}, true},
		{"post_oembed", &fakeIG{gql: `{"data":{}}`, embed: igAnswer{status: 200, body: "invalid embed"}, oembed: igAnswer{status: 200, body: oembedPublic}}, false},
		{"profile_embed", &fakeIG{api: igAnswer{status: 200, body: `{"data":{}}`}, embed: igAnswer{status: 200, body: profileEmbed}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHelper(t, func(context.Context, string) (Post, *AppError) {
				return Post{}, igErr(http.StatusBadGateway, errorCodeUpstream, helperNoPost)
			})
			synctest.Test(t, func(t *testing.T) {
				tc.f.t = t
				store := newTestStore(t)
				a := newApp(Config{Store: store}, tc.f.pool(), offloadSigner{})
				var err *AppError
				if tc.name == "profile_embed" {
					_, err = a.getProfile(context.Background(), "instagram", nil)
				} else {
					_, err = a.getPost(context.Background(), "ABC123", nil)
				}
				synctest.Wait()
				var writes int
				if qerr := store.state.QueryRow("SELECT COUNT(*) FROM models").Scan(&writes); err != nil || qerr != nil || (writes == 1) != tc.persist {
					t.Fatalf("get = %v; model writes = %d, %v; want persisted %t", err, writes, qerr, tc.persist)
				}
			})
		})
	}
}

func TestOembedVerdictPicksTheFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name, oembed string
		status       int
		og           bool
		dcRetry      bool
	}{
		{"regional gate", `{"status":"fail","message":"geoblock_required","gating_type_thrift":2,"title":"Restricted Post","description":"d"}`, 400, true, true},
		{"public", oembedPublic, 200, false, true},
		{"account age gate", oembedGate12, 400, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHelper(t, func(context.Context, string) (Post, *AppError) {
				return Post{}, igErr(http.StatusNotFound, errorCodeUpstream, helperNoPost)
			})
			synctest.Test(t, func(t *testing.T) {
				// IPv6 hides the post; the DC proxy's GraphQL shows it.
				f := &fakeIG{t: t, gql: gqlFull, oembed: igAnswer{status: tc.status, body: tc.oembed}}
				if tc.og {
					f.og = igAnswer{status: 200, body: ogTestPage("ABC123")}
				}
				var v6GQL atomic.Int32
				v6 := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if strings.Contains(r.Header.Get("X-FB-Friendly-Name"), "PostRootContent") {
						v6GQL.Add(1)
						return mediaTestResponse(r, 200, nil, []byte(gqlHidden)), nil
					}
					return f.pool().sessions[0].client.Transport.RoundTrip(r)
				})}
				usage := newEgressUsage(egressPoolSize)
				v6Pool := func() *SessionPool {
					return &SessionPool{addrs: newEgressAddrs(egressPoolSize, usage), sessions: []*Session{{name: "v6-1", addr: 0, client: v6}, {name: "v6-2", addr: 1, client: v6}}}
				}
				a := newApp(Config{EgressPercent: 100}, f.pool(), offloadSigner{})
				a.v6, a.v6Pages = v6Pool(), v6Pool()
				post, err := a.getPost(context.Background(), "ABC123", nil)
				if tc.dcRetry && (err != nil || post.Partial || post.Username != "instagram") {
					t.Fatalf("getPost = %+v, %v; want the DC GraphQL post", post, err)
				}
				if _, kept := a.ogPosts.localGet("ABC123"); tc.dcRetry && kept {
					t.Fatal("a full post must drop the stored partial card")
				}
				if got := f.count("gql"); (got == 1) != tc.dcRetry || v6GQL.Load() != 1 {
					t.Fatalf("DC GraphQL calls = %d, IPv6 = %d; want DC retry %t", got, v6GQL.Load(), tc.dcRetry)
				}
				if f.count("ruling") != 0 {
					t.Fatal("the ruling only follows an oEmbed 404")
				}
			})
		})
	}

	t.Run("skips DC retry when hidden answer already came from DC", func(t *testing.T) {
		setHelper(t, func(context.Context, string) (Post, *AppError) {
			return Post{}, igErr(http.StatusNotFound, errorCodeUpstream, helperNoPost)
		})
		synctest.Test(t, func(t *testing.T) {
			f := &fakeIG{t: t, gql: gqlHidden, oembed: igAnswer{status: 200, body: oembedPublic}}
			a := newApp(Config{EgressPercent: 0}, f.pool(), offloadSigner{})
			a.v6 = &SessionPool{addrs: newEgressAddrs(egressPoolSize, nil), sessions: []*Session{{name: "v6-1", addr: 0}}}
			if _, err := a.getPost(context.Background(), "ABC123", nil); err != nil {
				t.Fatalf("getPost = %v", err)
			}
			if got := f.count("gql"); got != 1 {
				t.Fatalf("DC GraphQL calls = %d, want 1 (no redundant DC retry)", got)
			}
		})
	})
}
