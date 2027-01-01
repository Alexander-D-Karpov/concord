package auth

import (
	"context"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/auth/oauth"
	apperr "github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/google/uuid"
)

const pocketCookie = "__Host-concord-pocket"

type pocketChoice struct {
	State, Redirect, Form string
	Profile               oauth.UserInfo
}

func pocketCallback(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Path == "/auth/pocket/callback" && u.RawQuery == "" && u.Fragment == ""
}

func pocketLoopback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port >= 1024 && port <= 65535 && raw == "http://127.0.0.1:"+strconv.Itoa(port)+"/callback"
}

// Pocket ID sees the server's fixed HTTPS callback. The native app receives
// only a short-lived single-use ticket, never the provider's code or tokens.
func (s *Service) RegisterPocket(mux *http.ServeMux) {
	if s.cache == nil || s.oauth == nil || !pocketCallback(s.oauth.DefaultRedirect("pocket")) {
		return
	}
	mux.HandleFunc("GET /auth/pocket/start", s.pocketStart)
	mux.HandleFunc("GET /auth/pocket/callback", s.pocketReturn)
	mux.HandleFunc("POST /auth/pocket/choose", s.pocketChoose)
}

func pocketHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; style-src 'unsafe-inline'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func setPocketCookie(w http.ResponseWriter, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: pocketCookie, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func expired(w http.ResponseWriter) {
	http.Error(w, "This sign-in expired. Please start again in Concord.", http.StatusForbidden)
}

func (s *Service) pocketStart(w http.ResponseWriter, r *http.Request) {
	pocketHeaders(w)
	state := r.URL.Query().Get("state")
	var fs oauthFlowState
	if state == "" || s.cache.Get(r.Context(), oauthStateKey(state), &fs) != nil || fs.Provider != "pocket" || !pocketLoopback(fs.RedirectURI) {
		expired(w)
		return
	}
	dest, err := s.oauth.BuildAuthURL("pocket", s.oauth.DefaultRedirect("pocket"), state, fs.Verifier)
	if err != nil {
		expired(w)
		return
	}
	browser := oauth.GenerateState()
	if browser == "" {
		expired(w)
		return
	}
	ok, err := s.cache.SetNX(r.Context(), "pocket:browser:"+state, browser, oauthStateTTL)
	if err != nil || !ok {
		expired(w)
		return
	}
	setPocketCookie(w, browser, int(oauthStateTTL.Seconds()))
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (s *Service) pocketReturn(w http.ResponseWriter, r *http.Request) {
	pocketHeaders(w)
	ctx := r.Context()
	q := r.URL.Query()
	state := q.Get("state")
	var fs oauthFlowState
	var browser string
	ck, err := r.Cookie(pocketCookie)
	if err != nil || state == "" || s.cache.Take(ctx, "pocket:browser:"+state, &browser) != nil || browser != ck.Value ||
		s.cache.Get(ctx, oauthStateKey(state), &fs) != nil || fs.Provider != "pocket" || !pocketLoopback(fs.RedirectURI) {
		expired(w)
		return
	}
	setPocketCookie(w, "", -1)
	if q.Get("error") != "" || q.Get("code") == "" {
		_ = s.cache.Delete(ctx, oauthStateKey(state))
		http.Redirect(w, r, fs.RedirectURI+"?"+url.Values{"error": {"access_denied"}, "state": {state}}.Encode(), http.StatusSeeOther)
		return
	}
	info, err := s.oauth.Exchange(ctx, "pocket", q.Get("code"), s.oauth.DefaultRedirect("pocket"), fs.Verifier)
	if err != nil {
		expired(w)
		return
	}
	_, err = s.usersRepo.GetByOAuth(ctx, "pocket", info.ID)
	choice := pocketChoice{State: state, Redirect: fs.RedirectURI, Profile: *info}
	if err == nil {
		s.pocketTicket(w, r, choice)
		return
	}
	if !apperr.IsNotFound(err) {
		expired(w)
		return
	}
	s.showPocketChoice(w, r, choice, "")
}

var choosePocket = template.Must(template.New("link").Parse(`<!doctype html>
<html lang="ru"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Вход в Concord</title>
<style>body{font:16px system-ui;color-scheme:light dark;margin:10vh auto;padding:0 20px;max-width:26em}h1{font-size:1.6em}input,button{display:block;box-sizing:border-box;width:100%;padding:.8em;margin:.5em 0 1em;border-radius:.6em;font:inherit;border:1px solid #888}button{cursor:pointer}button:first-of-type{background:#4d4bc6;color:white;border:0}p{overflow-wrap:anywhere}small{color:#e26b56}</style>
<h1>Вход в Concord</h1><p>Pocket ID · {{.Email}}</p>
<p>Уже есть профиль? Подтвердите вход в Concord, чтобы сохранить чаты и права.</p>
{{if .Error}}<small role="alert">{{.Error}}</small>{{end}}
<form method="post" action="/auth/pocket/choose">
<input type="hidden" name="form" value="{{.Form}}">
<label>Имя пользователя<input name="handle" required autocomplete="username"></label>
<label>Пароль Concord<input type="password" name="password" required autocomplete="current-password"></label>
<button name="action" value="link">Привязать к моему профилю</button>
<button name="action" value="create" formnovalidate>Создать новый профиль</button></form></html>`))

func (s *Service) showPocketChoice(w http.ResponseWriter, r *http.Request, x pocketChoice, msg string) {
	id := oauth.GenerateState()
	x.Form = oauth.GenerateState()
	if id == "" || x.Form == "" || s.cache.Set(r.Context(), "pocket:choice:"+id, x, 5*time.Minute) != nil {
		expired(w)
		return
	}
	setPocketCookie(w, id, 300)
	// Keep Origin on the same-site POST without sending the callback query as Referer.
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = choosePocket.Execute(w, map[string]string{"Form": x.Form, "Email": x.Profile.Email, "Error": msg})
}

func (s *Service) pocketChoose(w http.ResponseWriter, r *http.Request) {
	pocketHeaders(w)
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	callback := s.oauth.DefaultRedirect("pocket")
	ck, err := r.Cookie(pocketCookie)
	if err != nil || r.Header.Get("Origin") != strings.TrimSuffix(callback, "/auth/pocket/callback") || r.ParseForm() != nil {
		expired(w)
		return
	}
	ctx := r.Context()
	var x pocketChoice
	var fs oauthFlowState
	if s.cache.Take(ctx, "pocket:choice:"+ck.Value, &x) != nil || x.Form != r.PostForm.Get("form") ||
		s.cache.Get(ctx, oauthStateKey(x.State), &fs) != nil || fs.Provider != "pocket" || fs.RedirectURI != x.Redirect || !pocketLoopback(x.Redirect) {
		expired(w)
		return
	}
	setPocketCookie(w, "", -1)
	switch r.PostForm.Get("action") {
	case "link":
		var uid uuid.UUID
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			claims, e := s.jwt.ValidateAccessToken(token)
			if e != nil {
				expired(w)
				return
			}
			uid, err = uuid.Parse(claims.UserID)
			if err != nil {
				expired(w)
				return
			}
		} else {
			u, e := s.checkPassword(ctx, strings.TrimSpace(r.PostForm.Get("handle")), r.PostForm.Get("password"))
			if e != nil {
				s.showPocketChoice(w, r, x, "Не удалось подтвердить профиль. Проверьте данные или попробуйте позже.")
				return
			}
			uid = u.ID
		}
		err = s.usersRepo.LinkPocket(ctx, uid, x.Profile.ID)
	case "create":
		handle, e := s.uniqueHandle(ctx, x.Profile.Email, x.Profile.Name)
		if e != nil {
			expired(w)
			return
		}
		name := x.Profile.Name
		if name == "" {
			name = handle
		}
		err = s.usersRepo.CreatePocket(ctx, &users.User{ID: uuid.New(), Handle: handle, DisplayName: name}, x.Profile.ID)
	default:
		expired(w)
		return
	}
	if err != nil {
		http.Error(w, "Profile already linked or unavailable.", http.StatusConflict)
		return
	}
	s.pocketTicket(w, r, x)
}

func (s *Service) pocketTicket(w http.ResponseWriter, r *http.Request, x pocketChoice) {
	code := oauth.GenerateState()
	if code == "" || s.cache.Set(r.Context(), "pocket:ticket:"+code, []string{x.State, x.Profile.ID}, 90*time.Second) != nil {
		expired(w)
		return
	}
	http.Redirect(w, r, x.Redirect+"?"+url.Values{"code": {code}, "state": {x.State}}.Encode(), http.StatusSeeOther)
}

func (s *Service) completePocket(ctx context.Context, fs oauthFlowState, state, code string) (*Tokens, error) {
	var ticket []string
	if !pocketLoopback(fs.RedirectURI) || code == "" || s.cache.Take(ctx, "pocket:ticket:"+code, &ticket) != nil || len(ticket) != 2 || ticket[0] != state {
		return nil, apperr.Unauthorized("invalid Pocket ID sign-in")
	}
	user, err := s.usersRepo.GetByOAuth(ctx, "pocket", ticket[1])
	if err != nil {
		return nil, apperr.Unauthorized("Pocket ID profile unavailable")
	}
	return s.issueTokens(ctx, user)
}
