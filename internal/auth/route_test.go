package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
)

func TestExtensionSignInWithoutGmail(t *testing.T) {
	svc, u := newTestService(t)
	svc.cfg.FrontendURL = "https://airletter.example"
	svc.cfg.ExtensionID = "abcdefghijklmnopabcdefghijklmnop"
	const password = "test-password"
	var err error
	u.PasswordHash, err = HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.Use(sessions.Sessions("oauth", cookie.NewStore([]byte("test-session-secret"))))
	api := router.Group("/api")
	RegisterRoutes(api, api.Group("", RequireAccessToken(svc)), svc, svc.cfg)

	request := func(method, path, body string, cookies ...*http.Cookie) *http.Response {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response.Result()
	}
	start := request(http.MethodGet, "/api/auth/extension/start?state=extension-state&account_only=1", "")
	loginURL, err := start.Location()
	if err != nil || start.StatusCode != http.StatusFound || loginURL.Path != "/login" {
		t.Fatalf("start: status %d, redirect %v, error %v", start.StatusCode, loginURL, err)
	}
	complete := loginURL.Query().Get("next")
	if complete != extensionCompletePath+"?account_only=1" {
		t.Fatalf("unexpected login return path %q", complete)
	}
	if denied := request(http.MethodGet, complete, "", start.Cookies()...); denied.Header.Get("Location") != loginURL.String() {
		t.Fatalf("unauthenticated completion: status %d, redirect %q", denied.StatusCode, denied.Header.Get("Location"))
	}

	loginBody := `{"email":"` + u.Email + `","password":"` + password + `"}`
	login := request(http.MethodPost, "/api/auth/login", loginBody)
	if login.StatusCode != http.StatusOK {
		t.Fatalf("password sign-in: status %d", login.StatusCode)
	}
	cookies := append(start.Cookies(), login.Cookies()...)
	finished := request(http.MethodGet, complete, "", cookies...)
	callback, err := finished.Location()
	if err != nil || finished.StatusCode != http.StatusFound || callback.Host != svc.cfg.ExtensionID+".chromiumapp.org" {
		t.Fatalf("extension callback: status %d, redirect %v, error %v", finished.StatusCode, callback, err)
	}
	if callback.Query().Get("state") != "extension-state" || callback.Query().Get("code") == "" {
		t.Fatal("extension callback is missing the matching state or login code")
	}
	exchangeBody := `{"code":"` + callback.Query().Get("code") + `"}`
	if exchanged := request(http.MethodPost, "/api/auth/exchange", exchangeBody); exchanged.StatusCode != http.StatusOK {
		t.Fatalf("extension code exchange: status %d", exchanged.StatusCode)
	}
	if replayed := request(http.MethodPost, "/api/auth/exchange", exchangeBody); replayed.StatusCode != http.StatusUnauthorized {
		t.Fatalf("extension code replay: status %d", replayed.StatusCode)
	}

	connect := request(http.MethodGet, "/api/integrations/google/connect?consent=1", "")
	connectLogin, err := url.Parse(connect.Header.Get("Location"))
	if err != nil || connect.StatusCode != http.StatusFound || connectLogin.Query().Get("next") != "/api/integrations/google/connect?consent=1" {
		t.Fatalf("expired web session: status %d, redirect %v, error %v", connect.StatusCode, connectLogin, err)
	}
}
