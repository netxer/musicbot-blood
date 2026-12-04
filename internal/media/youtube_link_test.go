package media

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type memYouTubeCookieStore struct {
	mu    sync.Mutex
	users map[string]struct {
		label   string
		cookies []BrowserCookie
		updated time.Time
	}
}

func newMemYouTubeCookieStore() *memYouTubeCookieStore {
	return &memYouTubeCookieStore{
		users: make(map[string]struct {
			label   string
			cookies []BrowserCookie
			updated time.Time
		}),
	}
}

func (s *memYouTubeCookieStore) LoadUserYouTubeCookies(_ context.Context, userIDs ...string) (string, []BrowserCookie, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, uid := range userIDs {
		if rec, ok := s.users[uid]; ok && len(rec.cookies) > 0 {
			cp := append([]BrowserCookie(nil), rec.cookies...)
			return uid, cp, rec.updated, nil
		}
	}
	return "", nil, time.Time{}, nil
}

func (s *memYouTubeCookieStore) SaveUserYouTubeCookies(_ context.Context, discordUserID, accountLabel string, cookies []BrowserCookie, updatedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[discordUserID] = struct {
		label   string
		cookies []BrowserCookie
		updated time.Time
	}{
		label:   accountLabel,
		cookies: append([]BrowserCookie(nil), cookies...),
		updated: updatedAt,
	}
	return nil
}

func (s *memYouTubeCookieStore) DeleteUserYouTubeCookies(_ context.Context, discordUserID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.users, discordUserID)
	return nil
}

func (s *memYouTubeCookieStore) UserYouTubeLinkStatus(_ context.Context, discordUserID string) (bool, string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.users[discordUserID]
	if !ok {
		return false, "", time.Time{}, nil
	}
	return true, rec.label, rec.updated, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestIsAllowedYTLoginProxyHost(t *testing.T) {
	allowed := []string{
		"accounts.google.com",
		"ACCOUNTS.GOOGLE.COM",
		"accounts.google.com:443",
		"google.com",
		"consent.google.com",
		"www.youtube.com",
		"m.youtube.com",
		"accounts.youtube.com",
		"youtube.com",
		"www.gstatic.com",
		"fonts.googleapis.com",
		"lh3.googleusercontent.com",
		"yt3.ggpht.com",
		"i.ytimg.com",
	}
	for _, h := range allowed {
		if norm, ok := isAllowedYTLoginProxyHost(h); !ok || norm == "" {
			t.Fatalf("expected %q to be allowed", h)
		}
	}

	denied := []string{
		"",
		"localhost",
		"127.0.0.1",
		"169.254.169.254",
		"[::1]",
		"accounts.google.com:8443",
		"accounts.google.com:80",
		"evil.com",
		"notyoutube.com",
		"youtube.com.evil.com",
		"google.com.evil.com",
		"gstatic.com",
		"googleapis.com",
		"metadata.google.internal",
		"foo.local",
		"accounts.google.com/path",
	}
	for _, h := range denied {
		if _, ok := isAllowedYTLoginProxyHost(h); ok {
			t.Fatalf("expected %q to be denied", h)
		}
	}
}

func TestYouTubeLinkManager_ProxiedHTTPSLoginFlowAndCapture(t *testing.T) {
	var (
		mu             sync.Mutex
		seenUpstream   []string
		seenCookies    map[string]string
		seenOrigins    map[string]string
		seenReferers   map[string]string
		seenFormAction string
	)
	seenCookies = make(map[string]string)
	seenOrigins = make(map[string]string)
	seenReferers = make(map[string]string)

	upstreamMux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.Host + r.URL.Path
		mu.Lock()
		seenUpstream = append(seenUpstream, key)
		seenCookies[key] = r.Header.Get("Cookie")
		seenOrigins[key] = r.Header.Get("Origin")
		seenReferers[key] = r.Header.Get("Referer")
		mu.Unlock()

		switch {
		case r.Host == "accounts.google.com" && r.URL.Path == "/ServiceLogin" && r.Method == http.MethodGet:
			http.SetCookie(w, &http.Cookie{
				Name:     "GAPS",
				Value:    "gaps-1",
				Domain:   "accounts.google.com",
				Path:     "/",
				HttpOnly: true,
				Secure:   true,
			})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'self'")
			w.Header().Set("X-Frame-Options", "DENY")
			_, _ = io.WriteString(w, `<!doctype html><html><head><meta http-equiv="Content-Security-Policy" content="script-src 'none'"><title>Sign in</title></head><body>`+
				`<script src="https://www.gstatic.com/accounts/login.js"></script>`+
				`<form method="POST" action="https://accounts.google.com/signin/challenge?continue=https%3A%2F%2Fwww.youtube.com%2F">`+
				`<input type="hidden" name="next" value="https://bot.example.com/ytlink/TOKEN_PLACEHOLDER/p/www.youtube.com/">`+
				`</form>`+
				`<a href="/_/AccountSettings">Settings</a>`+
				`</body></html>`)

		case r.Host == "accounts.google.com" && r.URL.Path == "/signin/challenge" && r.Method == http.MethodPost:
			bodyBytes, _ := io.ReadAll(r.Body)
			vals, _ := url.ParseQuery(string(bodyBytes))
			mu.Lock()
			seenFormAction = vals.Get("next")
			mu.Unlock()

			http.SetCookie(w, &http.Cookie{
				Name:     "SID",
				Value:    "google-sid",
				Domain:   ".google.com",
				Path:     "/",
				HttpOnly: true,
				Secure:   true,
			})
			http.Redirect(w, r, "https://accounts.youtube.com/accounts/SetSID?continue=https%3A%2F%2Fwww.youtube.com%2F", http.StatusFound)

		case r.Host == "accounts.youtube.com" && r.URL.Path == "/accounts/SetSID":
			http.SetCookie(w, &http.Cookie{
				Name:     "SID",
				Value:    "yt-sid-xyz",
				Domain:   ".youtube.com",
				Path:     "/",
				HttpOnly: true,
				Secure:   true,
			})
			http.SetCookie(w, &http.Cookie{
				Name:   "SAPISID",
				Value:  "yt-sapi-xyz",
				Domain: ".youtube.com",
				Path:   "/",
				Secure: true,
			})
			http.SetCookie(w, &http.Cookie{
				Name:   "EVIL",
				Value:  "should-be-ignored",
				Domain: ".notyoutube.com",
				Path:   "/",
			})
			http.Redirect(w, r, "https://www.youtube.com/", http.StatusFound)

		case r.Host == "www.youtube.com" && r.URL.Path == "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<!doctype html><html><head><title>YouTube</title></head><body><script>var yt={"channelHandle":"@proxyhandle"};</script></body></html>`)

		case r.Host == "accounts.google.com" && r.URL.Path == "/_/AccountSettings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)

		default:
			http.NotFound(w, r)
		}
	})

	store := newMemYouTubeCookieStore()
	var unlinkedUser string
	mgr := NewYouTubeLinkManager(YouTubeLinkConfig{
		PublicBaseURL: "https://bot.example.com",
		DeviceName:    "Test Bot",
		LinkTTL:       30 * time.Second,
		Store:         store,
		OnUnlink:      func(uid string) { unlinkedUser = uid },
	})
	mgr.upstreamTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		upstreamMux.ServeHTTP(rec, r)
		return rec.Result(), nil
	})
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	sess, err := mgr.StartLink(ctx, "discord-user-7")
	if err != nil {
		t.Fatalf("StartLink error: %v", err)
	}
	if !strings.HasPrefix(sess.URL, "https://bot.example.com/ytlink/") {
		t.Fatalf("unexpected link URL: %q", sess.URL)
	}
	token := strings.TrimPrefix(sess.URL, "https://bot.example.com/ytlink/")

	// Reuse active session returns same URL.
	sess2, err := mgr.StartLink(ctx, "discord-user-7")
	if err != nil || sess2.URL != sess.URL {
		t.Fatalf("expected StartLink reuse, got (%v, %v)", sess2, err)
	}

	httpSrv := httptest.NewServer(mgr)
	defer httpSrv.Close()

	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Entry GET /ytlink/<token> sets routing cookie and redirects to accounts.google.com proxy path.
	resp, err := noRedirectClient.Get(httpSrv.URL + "/ytlink/" + token)
	if err != nil {
		t.Fatalf("GET entry error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("entry status = %d, want 302", resp.StatusCode)
	}
	loc1 := resp.Header.Get("Location")
	if !strings.HasPrefix(loc1, "/ytlink/"+token+"/p/accounts.google.com/ServiceLogin") {
		t.Fatalf("unexpected entry redirect Location: %q", loc1)
	}
	var routingCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == ytLinkRoutingCookieName {
			routingCookie = c
		}
	}
	if routingCookie == nil {
		t.Fatalf("expected %s routing cookie to be set", ytLinkRoutingCookieName)
	}

	// 2. Follow entry redirect -> accounts.google.com/ServiceLogin.
	resp, err = noRedirectClient.Get(httpSrv.URL + loc1)
	if err != nil {
		t.Fatalf("GET ServiceLogin error: %v", err)
	}
	loginBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ServiceLogin status = %d, want 200", resp.StatusCode)
	}
	// Upstream Set-Cookie and CSP/X-Frame-Options must NEVER reach the user's browser.
	for _, c := range resp.Cookies() {
		if c.Name == "GAPS" || c.Name == "SID" || c.Name == "SAPISID" {
			t.Fatalf("upstream cookie %q leaked to user browser!", c.Name)
		}
	}
	if resp.Header.Get("Content-Security-Policy") != "" || resp.Header.Get("X-Frame-Options") != "" {
		t.Fatalf("security headers were not stripped: csp=%q xfo=%q", resp.Header.Get("Content-Security-Policy"), resp.Header.Get("X-Frame-Options"))
	}
	loginHTML := string(loginBytes)
	if strings.Contains(loginHTML, `http-equiv="Content-Security-Policy"`) {
		t.Fatalf("meta CSP tag was not removed")
	}
	if !strings.Contains(loginHTML, `src="/ytlink/`+token+`/p/www.gstatic.com/accounts/login.js"`) {
		t.Fatalf("expected gstatic script src to be rewritten, got:\n%s", loginHTML)
	}
	if !strings.Contains(loginHTML, `action="/ytlink/`+token+`/p/accounts.google.com/signin/challenge?continue=https%3A%2F%2Fwww.youtube.com%2F"`) {
		t.Fatalf("expected form action rewritten with continue= preserved, got:\n%s", loginHTML)
	}
	if !strings.Contains(loginHTML, `href="/ytlink/`+token+`/p/accounts.google.com/_/AccountSettings"`) {
		t.Fatalf("expected root-relative href rewritten, got:\n%s", loginHTML)
	}
	if !strings.Contains(loginHTML, "window.fetch") || !strings.Contains(loginHTML, "XMLHttpRequest") {
		t.Fatalf("expected JS proxy hook injected after <head>")
	}

	// 3. Test root-relative fallback via Referer and routing cookie (e.g. unprefixed AJAX call).
	fbReq, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/_/AccountSettings", nil)
	fbReq.Header.Set("Referer", httpSrv.URL+"/ytlink/"+token+"/p/accounts.google.com/ServiceLogin")
	fbReq.AddCookie(routingCookie)
	fbResp, err := noRedirectClient.Do(fbReq)
	if err != nil {
		t.Fatalf("fallback request error: %v", err)
	}
	fbBody, _ := io.ReadAll(fbResp.Body)
	_ = fbResp.Body.Close()
	if fbResp.StatusCode != http.StatusOK || string(fbBody) != `{"ok":true}` {
		t.Fatalf("fallback response = (%d, %q)", fbResp.StatusCode, string(fbBody))
	}
	// Verify server-side jar sent GAPS cookie upstream and did not send musicbot_ytlink upstream.
	mu.Lock()
	ajaxCookie := seenCookies["GET accounts.google.com/_/AccountSettings"]
	ajaxRef := seenReferers["GET accounts.google.com/_/AccountSettings"]
	mu.Unlock()
	if !strings.Contains(ajaxCookie, "GAPS=gaps-1") || strings.Contains(ajaxCookie, ytLinkRoutingCookieName) {
		t.Fatalf("unexpected upstream Cookie header: %q", ajaxCookie)
	}
	if ajaxRef != "https://accounts.google.com/ServiceLogin" {
		t.Fatalf("rewritten Referer = %q, want https://accounts.google.com/ServiceLogin", ajaxRef)
	}

	// 4. Test SSRF rejection on disallowed host.
	ssrfResp, err := noRedirectClient.Get(httpSrv.URL + "/ytlink/" + token + "/p/169.254.169.254/latest/meta-data/")
	if err != nil {
		t.Fatalf("SSRF request error: %v", err)
	}
	_ = ssrfResp.Body.Close()
	if ssrfResp.StatusCode != http.StatusForbidden {
		t.Fatalf("SSRF status = %d, want 403", ssrfResp.StatusCode)
	}

	// 5. Submit login form POST -> accounts.google.com/signin/challenge -> redirects to accounts.youtube.com/accounts/SetSID.
	form := url.Values{
		"next": {"https://bot.example.com/ytlink/" + token + "/p/www.youtube.com/"},
	}
	postReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/ytlink/"+token+"/p/accounts.google.com/signin/challenge", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("Origin", httpSrv.URL)
	postResp, err := noRedirectClient.Do(postReq)
	if err != nil {
		t.Fatalf("POST challenge error: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusFound {
		t.Fatalf("POST challenge status = %d, want 302", postResp.StatusCode)
	}
	loc2 := postResp.Header.Get("Location")
	if !strings.HasPrefix(loc2, "/ytlink/"+token+"/p/accounts.youtube.com/accounts/SetSID") {
		t.Fatalf("unexpected SetSID redirect: %q", loc2)
	}
	mu.Lock()
	gotFormNext := seenFormAction
	gotOrigin := seenOrigins["POST accounts.google.com/signin/challenge"]
	mu.Unlock()
	if gotFormNext != "https://www.youtube.com/" {
		t.Fatalf("un-proxied form field = %q, want https://www.youtube.com/", gotFormNext)
	}
	if gotOrigin != "https://accounts.google.com" {
		t.Fatalf("rewritten Origin = %q, want https://accounts.google.com", gotOrigin)
	}

	// 6. Follow SetSID redirect -> sets .youtube.com cookies -> redirects to www.youtube.com/.
	setSIDResp, err := noRedirectClient.Get(httpSrv.URL + loc2)
	if err != nil {
		t.Fatalf("GET SetSID error: %v", err)
	}
	_ = setSIDResp.Body.Close()
	if setSIDResp.StatusCode != http.StatusFound {
		t.Fatalf("SetSID status = %d, want 302", setSIDResp.StatusCode)
	}
	loc3 := setSIDResp.Header.Get("Location")
	if loc3 != "/ytlink/"+token+"/p/www.youtube.com/" {
		t.Fatalf("unexpected YouTube home redirect: %q", loc3)
	}

	// 7. Follow final redirect to www.youtube.com/ -> triggers completion & saves cookies to SQLite.
	finalResp, err := noRedirectClient.Get(httpSrv.URL + loc3)
	if err != nil {
		t.Fatalf("GET final YouTube error: %v", err)
	}
	finalBody, _ := io.ReadAll(finalResp.Body)
	_ = finalResp.Body.Close()
	if finalResp.StatusCode != http.StatusOK {
		t.Fatalf("final status = %d, want 200", finalResp.StatusCode)
	}
	if !strings.Contains(string(finalBody), "YouTube Linked") || !strings.Contains(string(finalBody), "@proxyhandle") {
		t.Fatalf("expected completion HTML with account handle, got:\n%s", string(finalBody))
	}
	var clearedRouting bool
	for _, c := range finalResp.Cookies() {
		if c.Name == ytLinkRoutingCookieName && c.MaxAge < 0 {
			clearedRouting = true
		}
	}
	if !clearedRouting {
		t.Fatalf("expected %s routing cookie to be cleared on completion", ytLinkRoutingCookieName)
	}

	select {
	case <-sess.Done:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for sess.Done")
	}
	label, resErr := sess.Result()
	if resErr != nil || label != "@proxyhandle" {
		t.Fatalf("Result = (%q, %v), want (@proxyhandle, nil)", label, resErr)
	}

	// 8. Verify cookies saved in store and EVIL domain cookie excluded.
	owner, cookies, _, err := store.LoadUserYouTubeCookies(ctx, "discord-user-7")
	if err != nil || owner != "discord-user-7" {
		t.Fatalf("LoadUserYouTubeCookies = (%q, %v)", owner, err)
	}
	if !HasAuthenticatedYouTubeSession(cookies) {
		t.Fatalf("saved cookies do not form authenticated YouTube session: %+v", cookies)
	}
	for _, c := range cookies {
		if c.Name == "EVIL" {
			t.Fatalf("non-YouTube cookie should have been filtered out")
		}
	}

	// 9. Verify single-use: revisiting the token returns 410 Gone.
	reuseResp, err := noRedirectClient.Get(httpSrv.URL + "/ytlink/" + token)
	if err != nil {
		t.Fatalf("reuse GET error: %v", err)
	}
	_ = reuseResp.Body.Close()
	if reuseResp.StatusCode != http.StatusGone {
		t.Fatalf("reused link status = %d, want 410", reuseResp.StatusCode)
	}

	// 10. Verify Unlink deletes cookies and triggers callback.
	if err := mgr.Unlink(ctx, "discord-user-7"); err != nil {
		t.Fatalf("Unlink error: %v", err)
	}
	if unlinkedUser != "discord-user-7" {
		t.Fatalf("OnUnlink user = %q, want discord-user-7", unlinkedUser)
	}
	linked, _, _, _ := mgr.LinkStatus(ctx, "discord-user-7")
	if linked {
		t.Fatalf("expected unlinked after Unlink()")
	}
}

func TestYTProxyCookieJar_ScopingAndExpiry(t *testing.T) {
	jar := newYTProxyCookieJar()
	now := time.Unix(1700000000, 0)

	jar.Store("accounts.google.com", "/signin/v2", []*http.Cookie{
		{Name: "HOSTONLY", Value: "1", Path: "/signin"},
		{Name: "DOM", Value: "2", Domain: "google.com", Path: "/"},
		{Name: "CROSS", Value: "3", Domain: "youtube.com", Path: "/"}, // rejected per RFC 6265
		{Name: "EXPIRED", Value: "4", Domain: "google.com", Path: "/", MaxAge: -1},
	}, now)

	// Host-only cookie must NOT be sent to other.google.com, while DOM must be sent.
	hdrOther := jar.CookieHeader("other.google.com", "/signin/v2", now)
	if hdrOther != "DOM=2" {
		t.Fatalf("other.google.com cookies = %q, want DOM=2", hdrOther)
	}

	// Path scoping: /signin matches /signin/v2 but not /other.
	hdrAccounts := jar.CookieHeader("accounts.google.com", "/signin/v2", now)
	if hdrAccounts != "HOSTONLY=1; DOM=2" {
		t.Fatalf("accounts.google.com /signin/v2 cookies = %q", hdrAccounts)
	}
	hdrAccountsOther := jar.CookieHeader("accounts.google.com", "/other", now)
	if hdrAccountsOther != "DOM=2" {
		t.Fatalf("accounts.google.com /other cookies = %q, want DOM=2", hdrAccountsOther)
	}

	// Cross-domain cookie must not exist in jar.
	for _, c := range jar.All() {
		if c.Name == "CROSS" || c.Name == "EXPIRED" {
			t.Fatalf("unexpected cookie stored: %+v", c)
		}
	}
}

func TestYouTubeLinkManager_ExpirationAndImport(t *testing.T) {
	store := newMemYouTubeCookieStore()
	mgr := NewYouTubeLinkManager(YouTubeLinkConfig{
		PublicBaseURL: "https://bot.example.com",
		LinkTTL:       40 * time.Millisecond,
		Store:         store,
	})
	defer func() { _ = mgr.Close() }()

	sess, err := mgr.StartLink(context.Background(), "user-exp")
	if err != nil {
		t.Fatalf("StartLink error: %v", err)
	}
	select {
	case <-sess.Done:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for link expiration")
	}
	if _, err := sess.Result(); err == nil {
		t.Fatalf("expected expiration error")
	}

	// ImportCookiesFile completes pending session and saves cookies.
	mgr2 := NewYouTubeLinkManager(YouTubeLinkConfig{
		PublicBaseURL: "https://bot.example.com",
		LinkTTL:       time.Minute,
		Store:         store,
	})
	defer func() { _ = mgr2.Close() }()

	pendingSess, err := mgr2.StartLink(context.Background(), "user-imp")
	if err != nil {
		t.Fatalf("StartLink error: %v", err)
	}
	netscape := "# Netscape HTTP Cookie File\n" +
		".youtube.com\tTRUE\t/\tTRUE\t2534023007\tSID\tsid-imp\n" +
		".youtube.com\tTRUE\t/\tTRUE\t2534023007\tSAPISID\tsapi-imp\n"
	cnt, err := mgr2.ImportCookiesFile(context.Background(), "user-imp", strings.NewReader(netscape))
	if err != nil || cnt != 2 {
		t.Fatalf("ImportCookiesFile = (%d, %v)", cnt, err)
	}
	select {
	case <-pendingSess.Done:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected pending session to finish on ImportCookiesFile")
	}
	if label, err := pendingSess.Result(); err != nil || label != "Imported Cookies" {
		t.Fatalf("Result = (%q, %v)", label, err)
	}
}

type failingSaveStore struct {
	*memYouTubeCookieStore
}

func (s *failingSaveStore) SaveUserYouTubeCookies(context.Context, string, string, []BrowserCookie, time.Time) error {
	return context.DeadlineExceeded
}

func TestYouTubeLinkManager_ServerSidePassiveFinishAndBodyAndHeaderGuards(t *testing.T) {
	// S1: Google batchexecute XHR sets .google.com SID+SAPISID and returns JSON with escaped URLs.
	// Server follows passive ServiceLogin -> SetSID -> YouTube and saves cookies even before/without browser follow-up.
	// S3: Non-HTML / non-document GET on www.youtube.com does not get hijacked with HTML completion.
	// S4: Alt-Svc, Report-To, NEL, Accept-CH, Critical-CH are stripped.
	store := newMemYouTubeCookieStore()
	mgr := NewYouTubeLinkManager(YouTubeLinkConfig{
		PublicBaseURL: "https://bot.example.com",
		DeviceName:    "Test Bot",
		LinkTTL:       30 * time.Second,
		Store:         store,
	})
	mgr.upstreamTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch {
		case r.Host == "accounts.google.com" && r.URL.Path == "/_/signin/batchexecute" && r.Method == http.MethodPost:
			http.SetCookie(rec, &http.Cookie{Name: "SID", Value: "g-sid", Domain: ".google.com", Path: "/", Secure: true})
			http.SetCookie(rec, &http.Cookie{Name: "SAPISID", Value: "g-sapi", Domain: ".google.com", Path: "/", Secure: true})
			rec.Header().Set("Content-Type", "application/json; charset=utf-8")
			rec.Header().Set("Alt-Svc", `h3=":443"`)
			rec.Header().Set("Report-To", `{"group":"default"}`)
			rec.Header().Set("NEL", `{"report_to":"default"}`)
			rec.Header().Set("Accept-CH", "Sec-CH-UA")
			rec.Header().Set("Critical-CH", "Sec-CH-UA")
			_, _ = io.WriteString(rec, `{"next":"https:\/\/accounts.google.com\/CheckCookie?continue=https:\/\/www.youtube.com\/","u":"https:\u002F\u002Fwww.youtube.com\u002F"}`)

		case r.Host == "accounts.google.com" && r.URL.Path == "/ServiceLogin":
			if !strings.Contains(r.Header.Get("Cookie"), "SID=g-sid") {
				http.Error(rec, "missing google SID", http.StatusUnauthorized)
				break
			}
			http.Redirect(rec, r, "https://accounts.youtube.com/accounts/SetSID?continue=https%3A%2F%2Fwww.youtube.com%2F", http.StatusFound)

		case r.Host == "accounts.youtube.com" && r.URL.Path == "/accounts/SetSID":
			http.SetCookie(rec, &http.Cookie{Name: "SID", Value: "yt-sid-passive", Domain: ".youtube.com", Path: "/", Secure: true})
			http.SetCookie(rec, &http.Cookie{Name: "SAPISID", Value: "yt-sapi-passive", Domain: ".youtube.com", Path: "/", Secure: true})
			http.Redirect(rec, r, "https://www.youtube.com/signin?action_handle_signin=true", http.StatusFound)

		case r.Host == "www.youtube.com":
			rec.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(rec, `<!doctype html><html><head><title>YouTube</title></head><body>{"channelHandle":"@passiveyt"}</body></html>`)

		default:
			http.NotFound(rec, r)
		}
		return rec.Result(), nil
	})
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	sess, err := mgr.StartLink(ctx, "user-passive")
	if err != nil {
		t.Fatalf("StartLink error: %v", err)
	}
	token := strings.TrimPrefix(sess.URL, "https://bot.example.com/ytlink/")

	httpSrv := httptest.NewServer(mgr)
	defer httpSrv.Close()

	resp, err := http.Post(httpSrv.URL+"/ytlink/"+token+"/p/accounts.google.com/_/signin/batchexecute", "application/x-www-form-urlencoded", strings.NewReader("f.req=1"))
	if err != nil {
		t.Fatalf("POST batchexecute error: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// S4: Alt-Svc/NEL/Report-To/Accept-CH/Critical-CH must be stripped.
	for _, h := range []string{"Alt-Svc", "Report-To", "NEL", "Accept-CH", "Critical-CH"} {
		if v := resp.Header.Get(h); v != "" {
			t.Fatalf("header %s leaked: %q", h, v)
		}
	}
	// S1: JSON escaped URLs must be rewritten to full absolute PublicBaseURL proxy URLs (even behind reverse proxy Host=127.0.0.1) so new URL(...) works.
	bodyStr := string(bodyBytes)
	const wantOrigin = "https://bot.example.com"
	slashOrigin := strings.ReplaceAll(wantOrigin, "/", `\/`)
	unicodeOrigin := strings.ReplaceAll(wantOrigin, "/", `\u002F`)
	if !strings.Contains(bodyStr, slashOrigin+`\/ytlink\/`+token+`\/p\/accounts.google.com\/CheckCookie`) {
		t.Fatalf("expected JSON slash-escaped absolute URL rewritten, got: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, unicodeOrigin+`\u002Fytlink\u002F`+token+`\u002Fp\u002Fwww.youtube.com\u002F`) {
		t.Fatalf("expected JSON unicode-escaped absolute URL rewritten, got: %s", bodyStr)
	}
	var parsedPayload map[string]string
	if err := json.Unmarshal(bodyBytes, &parsedPayload); err != nil {
		t.Fatalf("rewritten JSON invalid: %v (%s)", err, bodyStr)
	}
	for k, v := range parsedPayload {
		u, err := url.Parse(v)
		if err != nil || !u.IsAbs() || u.Scheme+"://"+u.Host != wantOrigin {
			t.Fatalf("decoded JSON key %q = %q (want origin %s): %v", k, v, wantOrigin, err)
		}
	}

	// S1: Session already finished & saved cookies to SQLite from the passive hop!
	select {
	case <-sess.Done:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected passive YouTube finish after Google SID+SAPISID")
	}
	label, resErr := sess.Result()
	if resErr != nil || label != "@passiveyt" {
		t.Fatalf("Result = (%q, %v), want (@passiveyt, nil)", label, resErr)
	}
	owner, cookies, _, err := store.LoadUserYouTubeCookies(ctx, "user-passive")
	if err != nil || owner != "user-passive" || !hasAuthenticatedYouTubeDomainSession(cookies) {
		t.Fatalf("passive cookies not saved properly: owner=%q cookies=%+v err=%v", owner, cookies, err)
	}

	// Browser's subsequent top-level GET renders the Linked page once, then token is 410 Gone.
	docResp, err := http.Get(httpSrv.URL + "/ytlink/" + token + "/p/www.youtube.com/")
	if err != nil {
		t.Fatalf("GET doc after passive finish error: %v", err)
	}
	docBody, _ := io.ReadAll(docResp.Body)
	_ = docResp.Body.Close()
	if docResp.StatusCode != http.StatusOK || !strings.Contains(string(docBody), "@passiveyt") {
		t.Fatalf("expected Linked page on follow-up GET, got %d: %s", docResp.StatusCode, string(docBody))
	}
	againResp, _ := http.Get(httpSrv.URL + "/ytlink/" + token + "/p/www.youtube.com/")
	_ = againResp.Body.Close()
	if againResp.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 Gone after consuming success view, got %d", againResp.StatusCode)
	}

	// S2 & S3: When SaveUserYouTubeCookies fails, full upstream YouTube HTML body is preserved (not blank),
	// and non-document subresources on youtube.com do not trigger completion.
	failMgr := NewYouTubeLinkManager(YouTubeLinkConfig{
		PublicBaseURL: "https://bot.example.com",
		LinkTTL:       30 * time.Second,
		Store:         &failingSaveStore{memYouTubeCookieStore: newMemYouTubeCookieStore()},
	})
	failMgr.upstreamTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch r.URL.Path {
		case "/set":
			http.SetCookie(rec, &http.Cookie{Name: "SID", Value: "yt-s", Domain: ".youtube.com", Path: "/"})
			http.SetCookie(rec, &http.Cookie{Name: "SAPISID", Value: "yt-a", Domain: ".youtube.com", Path: "/"})
			rec.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(rec, `{"subresource":true}`)
		case "/":
			rec.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(rec, `<!doctype html><html><head><title>YT</title></head><body>Full YouTube Body</body></html>`)
		}
		return rec.Result(), nil
	})
	defer func() { _ = failMgr.Close() }()

	failSess, err := failMgr.StartLink(ctx, "user-s2")
	if err != nil {
		t.Fatalf("StartLink error: %v", err)
	}
	failTok := strings.TrimPrefix(failSess.URL, "https://bot.example.com/ytlink/")
	failSrv := httptest.NewServer(failMgr)
	defer failSrv.Close()

	// S3: Non-HTML / non-document GET returns upstream JSON untouched.
	subReq, _ := http.NewRequest(http.MethodGet, failSrv.URL+"/ytlink/"+failTok+"/p/www.youtube.com/set", nil)
	subReq.Header.Set("Sec-Fetch-Dest", "script")
	subResp, err := http.DefaultClient.Do(subReq)
	if err != nil {
		t.Fatalf("subresource GET error: %v", err)
	}
	subBody, _ := io.ReadAll(subResp.Body)
	_ = subResp.Body.Close()
	if string(subBody) != `{"subresource":true}` {
		t.Fatalf("S3: subresource response was hijacked: %s", string(subBody))
	}

	// S2: Document GET where store fails still returns the full upstream HTML body!
	docReq, _ := http.NewRequest(http.MethodGet, failSrv.URL+"/ytlink/"+failTok+"/p/www.youtube.com/", nil)
	docReq.Header.Set("Sec-Fetch-Dest", "document")
	s2Resp, err := http.DefaultClient.Do(docReq)
	if err != nil {
		t.Fatalf("document GET error: %v", err)
	}
	s2Body, _ := io.ReadAll(s2Resp.Body)
	_ = s2Resp.Body.Close()
	if !strings.Contains(string(s2Body), "Full YouTube Body") {
		t.Fatalf("S2: upstream body lost after failed completion save, got: %s", string(s2Body))
	}
}

func TestYouTubeLinkManager_PassiveHopRateLimitAndHeaderForwarding(t *testing.T) {
	// N1/N2: Passive hop runs at most once within cooldown, skips non-HTML/non-JSON assets,
	// and forwards User-Agent/Accept-Language.
	var (
		mu              sync.Mutex
		passiveAttempts int
		passiveUA       string
		passiveLang     string
	)
	store := newMemYouTubeCookieStore()
	mgr := NewYouTubeLinkManager(YouTubeLinkConfig{
		PublicBaseURL: "https://bot.example.com",
		LinkTTL:       30 * time.Second,
		Store:         store,
	})
	mgr.upstreamTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch r.URL.Path {
		case "/login":
			http.SetCookie(rec, &http.Cookie{Name: "SID", Value: "g-sid", Domain: ".google.com", Path: "/"})
			http.SetCookie(rec, &http.Cookie{Name: "SAPISID", Value: "g-sapi", Domain: ".google.com", Path: "/"})
			rec.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(rec, `<html><head></head><body>ok</body></html>`)
		case "/asset.png":
			rec.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(rec, "png")
		case "/ServiceLogin":
			mu.Lock()
			passiveAttempts++
			passiveUA = r.Header.Get("User-Agent")
			passiveLang = r.Header.Get("Accept-Language")
			mu.Unlock()
			// Simulate an incomplete speedbump/interstitial (no YouTube cookies yet).
			rec.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(rec, `<html><body>challenge</body></html>`)
		}
		return rec.Result(), nil
	})
	defer func() { _ = mgr.Close() }()

	sess, err := mgr.StartLink(context.Background(), "user-n1")
	if err != nil {
		t.Fatalf("StartLink error: %v", err)
	}
	tok := strings.TrimPrefix(sess.URL, "https://bot.example.com/ytlink/")
	srv := httptest.NewServer(mgr)
	defer srv.Close()

	// 1. HTML login triggers 1 passive attempt with browser UA/Accept-Language.
	req1, _ := http.NewRequest(http.MethodGet, srv.URL+"/ytlink/"+tok+"/p/accounts.google.com/login", nil)
	req1.Header.Set("User-Agent", "CustomBrowser/1.0")
	req1.Header.Set("Accept-Language", "en-US,en;q=0.9")
	r1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("login GET error: %v", err)
	}
	_ = r1.Body.Close()

	// 2. Repeated HTML and PNG requests within cooldown do NOT trigger additional passive hops.
	for i := 0; i < 3; i++ {
		rp, _ := http.Get(srv.URL + "/ytlink/" + tok + "/p/www.gstatic.com/asset.png")
		_ = rp.Body.Close()
		rh, _ := http.Get(srv.URL + "/ytlink/" + tok + "/p/accounts.google.com/login")
		_ = rh.Body.Close()
	}

	mu.Lock()
	gotAttempts, gotUA, gotLang := passiveAttempts, passiveUA, passiveLang
	mu.Unlock()
	if gotAttempts != 1 {
		t.Fatalf("passiveAttempts = %d, want 1 (cooldown/asset guard)", gotAttempts)
	}
	if gotUA != "CustomBrowser/1.0" || gotLang != "en-US,en;q=0.9" {
		t.Fatalf("passive headers = (%q, %q)", gotUA, gotLang)
	}

	// N3: Unlink cleans up even after non-render completion.
	if err := mgr.Unlink(context.Background(), "user-n1"); err != nil {
		t.Fatalf("Unlink error: %v", err)
	}
	rGone, _ := http.Get(srv.URL + "/ytlink/" + tok)
	_ = rGone.Body.Close()
	if rGone.StatusCode != http.StatusGone {
		t.Fatalf("after Unlink status = %d, want 410", rGone.StatusCode)
	}
}

func TestYouTubeLinkManager_JavaScriptBundlesPassedThroughVerbatim(t *testing.T) {
	const rawJS = `var u = new URL("https://accounts.google.com/v3/signin/identifier");`
	store := newMemYouTubeCookieStore()
	mgr := NewYouTubeLinkManager(YouTubeLinkConfig{
		PublicBaseURL: "https://musicbot.sinofage.com",
		LinkTTL:       30 * time.Second,
		Store:         store,
	})
	mgr.upstreamTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = io.WriteString(rec, rawJS)
		return rec.Result(), nil
	})
	defer func() { _ = mgr.Close() }()

	sess, err := mgr.StartLink(context.Background(), "user-js")
	if err != nil {
		t.Fatalf("StartLink error: %v", err)
	}
	tok := strings.TrimPrefix(sess.URL, "https://musicbot.sinofage.com/ytlink/")
	srv := httptest.NewServer(mgr)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/ytlink/" + tok + "/p/www.gstatic.com/_/mss/boq-identity/_/js/k=test")
	if err != nil {
		t.Fatalf("GET js bundle error: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(got) != rawJS {
		t.Fatalf("JS bundle was modified:\n got: %s\nwant: %s", string(got), rawJS)
	}
}
