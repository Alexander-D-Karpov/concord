package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/auth/jwt"
	"github.com/Alexander-D-Karpov/concord/internal/auth/oauth"
	"github.com/Alexander-D-Karpov/concord/internal/common/config"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func TestPocketRedirects(t *testing.T) {
	for _, s := range []string{"http://localhost:5000/callback", "http://127.0.0.1:80/callback", "http://127.0.0.1:5124/other", "http://127.0.0.1:8888/callback?next=xyz", "http://127.0.0.1:1234@external.test/callback"} {
		if pocketLoopback(s) {
			t.Fatalf("unexpected redirect %q", s)
		}
	}
	if !pocketLoopback("http://127.0.0.1:5124/callback") {
		t.Fatal("ordinary native receiver rejected")
	}
}

func TestPocketLogin(t *testing.T) {
	ctx := context.Background()
	const origin = "https://concord.test"
	const callback = origin + "/auth/pocket/callback"
	const receiver = "http://127.0.0.1:5124/callback"
	subject := uuid.NewString()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			if r.FormValue("code_verifier") == "" || r.FormValue("redirect_uri") != callback {
				t.Error("bad exchange")
			}
			_, _ = fmt.Fprint(w, `{"access_token":"access","token_type":"Bearer"}`)
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer access" {
				t.Error("missing authorization")
			}
			_, _ = fmt.Fprintf(w, `{"sub":%q,"email":"a@example.org","email_verified":true,"name":"A"}`, subject)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	orig := oauth.Registry
	oauth.Registry = []oauth.ProviderDef{{Name: "pocket", AuthURL: fake.URL + "/auth", TokenURL: fake.URL + "/token", UserInfoURL: fake.URL + "/userinfo", Fields: oauth.FieldMap{ID: "sub", Email: "email", Name: "name"}}}
	t.Cleanup(func() { oauth.Registry = orig })
	pool := testutil.Pool(t)
	repo := users.NewRepository(pool)
	cache := newAuthTestCache(t)
	mgr := oauth.NewManager(map[string]oauth.Credentials{"pocket": {ClientID: "c", ClientSecret: "s", RedirectURLs: []string{callback}}}, nil, nil)
	svc := NewService(repo, pool, jwt.NewManager("test", "voice"), mgr, cache, config.AuthConfig{JWTExpiration: time.Minute, RefreshExpiration: time.Hour})
	mux := http.NewServeMux()
	svc.RegisterPocket(mux)
	password := "correct-test-password"
	hash, _ := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	h := string(hash)
	u := &users.User{Handle: "alice" + subject[:7], DisplayName: "A", PasswordHash: &h}
	if err := repo.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"cancel", "link", "existing", "create"} {
		if step == "create" {
			subject = uuid.NewString()
		}
		start, state, err := svc.BeginOAuth(ctx, "pocket", receiver)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", start, nil))
		if w.Code != 303 || !strings.Contains(w.Header().Get("Location"), "code_challenge_method=S256") {
			t.Fatal("missing PKCE")
		}
		suffix := "&code=ok"
		if step == "cancel" {
			suffix = "&error=access_denied"
		}
		req := httptest.NewRequest("GET", callback+"?state="+state+suffix, nil)
		req.AddCookie(w.Result().Cookies()[0])
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if step == "cancel" {
			if w.Code != 303 || !strings.Contains(w.Header().Get("Location"), "error=access_denied") {
				t.Fatal("cancellation")
			}
			if _, err = svc.CompleteOAuth(ctx, "pocket", "fake", state, receiver); err == nil {
				t.Fatal("cancelled state accepted")
			}
			continue
		}
		if step == "link" || step == "create" {
			if w.Code != 200 {
				t.Fatalf("choice %d", w.Code)
			}
			if w.Header().Get("Referrer-Policy") != "strict-origin" {
				t.Fatal("form must submit with the Concord origin")
			}
			ck := w.Result().Cookies()[1]
			var x pocketChoice
			if err := cache.Get(ctx, "pocket:choice:"+ck.Value, &x); err != nil {
				t.Fatal(err)
			}
			f := url.Values{"form": {x.Form}, "handle": {u.Handle}, "password": {password}, "action": {step}}
			req = httptest.NewRequest("POST", origin+"/auth/pocket/choose", strings.NewReader(f.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", origin)
			req.AddCookie(ck)
			w = httptest.NewRecorder()
			mux.ServeHTTP(w, req)
		}
		if w.Code != 303 {
			t.Fatalf("redirect %d", w.Code)
		}
		dest, _ := url.Parse(w.Header().Get("Location"))
		code := dest.Query().Get("code")
		if dest.Query().Get("state") != state || code == "" || code == "ok" {
			t.Fatal("invalid ticket")
		}
		if _, e := repo.GetByOAuth(ctx, "pocket", subject); e != nil {
			t.Fatalf("%s lookup: %v", step, e)
		}
		tok, err := svc.CompleteOAuth(ctx, "pocket", code, state, receiver)
		if err != nil {
			t.Fatal(err)
		}
		claims, err := svc.jwt.ValidateAccessToken(tok.AccessToken)
		if err != nil || (claims.UserID == u.ID.String()) != (step != "create") {
			t.Fatal("wrong account")
		}
		if _, err = svc.CompleteOAuth(ctx, "pocket", code, state, receiver); err == nil {
			t.Fatal("ticket replay")
		}
		if err := svc.RevokeRefreshToken(ctx, tok.RefreshToken); err != nil {
			t.Fatal(err)
		}
		if _, err = svc.RefreshToken(ctx, tok.RefreshToken); err == nil {
			t.Fatal("logout ignored")
		}
		if step == "link" {
			if err = repo.CreatePocket(ctx, &users.User{ID: uuid.New(), Handle: "other" + subject[:7], DisplayName: "B"}, subject); err == nil {
				t.Fatal("duplicate subject")
			}
		}
	}
	if err := repo.LinkPocket(ctx, u.ID, subject); err == nil {
		t.Fatal("reassigned subject")
	}
	if _, err := svc.LoginPassword(ctx, u.Handle, password); err != nil {
		t.Fatal("lost local sign-in")
	}
}
