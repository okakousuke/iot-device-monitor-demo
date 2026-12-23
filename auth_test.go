package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// テスト専用の架空の利用者。計算回数を減らし、ログイン済みのセッションを用意する。
const (
	testPassword = "test-only-password"
	adminToken   = "test-admin-token"
	viewerToken  = "test-viewer-token"
	expiredToken = "test-expired-token"
)

func cookie(rawURL, token string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		panic(err)
	}
	return "iot_session_" + u.Port() + "=" + token
}

func testAuth(t *testing.T, dir string, clock func() time.Time) *Auth {
	t.Helper()
	path := filepath.Join(dir, "auth.json")
	if _, err := os.Stat(path); err != nil {
		now := clock()
		b, _ := json.Marshal(authData{
			Users: []User{newUser("admin", RoleAdmin, testPassword, 1), newUser("viewer", RoleViewer, testPassword, 1)},
			Sessions: []Session{
				{hashToken(expiredToken), "admin", now.UnixMilli()},
				{hashToken(adminToken), "admin", now.Add(sessionTTL).UnixMilli()},
				{hashToken(viewerToken), "viewer", now.Add(sessionTTL).UnixMilli()},
			},
		})
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, _, err := openAuth(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// すべてのAPIについて、認証なし・不正・期限切れ・越権の要求が拒否され、状態が変わらないことを確認する。
func TestAccessControl(t *testing.T) {
	srv, m, _ := newTestServer(t)
	before, _ := json.Marshal(m.p)
	const none, viewer = 401, 403
	for _, api := range []struct {
		method, path, body         string
		anonymous, viewer, adminOK int
	}{
		{"GET", "/api/state", "", none, 200, 200},
		{"GET", "/api/events", "", none, 200, 200},
		{"POST", "/api/simulator", `{"deviceId":"D-01","mode":"down"}`, none, viewer, 204},
		{"POST", "/api/readings", `{"deviceId":"D-01","temperature":40}`, none, viewer, 204},
		{"POST", "/api/heartbeats", `{"deviceId":"D-01"}`, none, viewer, 204},
	} {
		do := func(headers ...string) int {
			req, _ := http.NewRequest(api.method, srv.URL+api.path, strings.NewReader(api.body))
			req.Header.Set("Content-Type", "application/json")
			for i := 0; i < len(headers); i += 2 {
				req.Header.Add(headers[i], headers[i+1])
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			return res.StatusCode
		}
		for name, h := range map[string][]string{
			"認証なし":      nil,
			"空のCookie":  {"Cookie", cookie(srv.URL, "")},
			"不正なCookie": {"Cookie", cookie(srv.URL, "x")},
			"保存値の流用":    {"Cookie", cookie(srv.URL, hashToken(adminToken))},
			"期限切れ":      {"Cookie", cookie(srv.URL, expiredToken)},
			"別ポートの名前":   {"Cookie", "iot_session_1=" + adminToken},
			"不正なトークン":   {"Authorization", "Bearer x"},
			"空のトークン":    {"Authorization", "Bearer "},
			"利用者のトークンを機器用として送信": {"Authorization", "Bearer " + adminToken},
			"権限の自己申告":           {"X-Role", "admin", "Cookie", "role=admin"},
		} {
			if got := do(h...); got != api.anonymous {
				t.Errorf("%s %s %s: status = %d, want %d", api.method, api.path, name, got, api.anonymous)
			}
		}
		if got := do("Cookie", cookie(srv.URL, viewerToken)); got != api.viewer {
			t.Errorf("%s %s 閲覧者: status = %d, want %d", api.method, api.path, got, api.viewer)
		}
		if after, _ := json.Marshal(m.p); string(after) != string(before) {
			t.Fatalf("%s %s: 拒否した要求で状態が変わった", api.method, api.path)
		}
		if got := do("Cookie", cookie(srv.URL, adminToken)); got != api.adminOK {
			t.Errorf("%s %s 管理者: status = %d, want %d", api.method, api.path, got, api.adminOK)
		}
		before, _ = json.Marshal(m.p)
	}
}

func TestDeviceTokenOnlySends(t *testing.T) {
	m, _, _ := newTestMonitor()
	a := testAuth(t, t.TempDir(), time.Now)
	h := newHandler(m, a, t.TempDir())
	for path, want := range map[string]int{
		"POST /api/readings": 204, "POST /api/heartbeats": 204, "POST /api/simulator": 403,
		"GET /api/state": 403, "GET /api/events": 403,
	} {
		method, p, _ := strings.Cut(path, " ")
		body := `{"deviceId":"D-01"}`
		if p == "/api/readings" {
			body = `{"deviceId":"D-01","temperature":40}`
		}
		req, _ := http.NewRequest(method, "http://localhost"+p, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+a.deviceToken)
		w := newRecorder()
		h.ServeHTTP(w, req)
		if w.status != want {
			t.Errorf("%s: status = %d, want %d", path, w.status, want)
		}
	}
}

type recorder struct {
	header http.Header
	status int
}

func newRecorder() *recorder                    { return &recorder{header: http.Header{}, status: 200} }
func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(s int)           { r.status = s }

func login(t *testing.T, base, name, password string, headers ...string) (*http.Response, string) {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"username": name, "password": password})
	req, _ := http.NewRequest("POST", base+"/api/login", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var v struct{ Error string }
	json.NewDecoder(res.Body).Decode(&v)
	return res, v.Error
}

func TestLoginAndLogout(t *testing.T) {
	srv, _, _ := newTestServer(t)
	res, _ := login(t, srv.URL, "viewer", testPassword, "Cookie", cookie(srv.URL, viewerToken))
	if res.StatusCode != 204 || len(res.Cookies()) != 1 {
		t.Fatalf("status = %d, cookies = %v", res.StatusCode, res.Cookies())
	}
	c := res.Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.MaxAge != int(sessionTTL.Seconds()) || len(c.Value) < 26 {
		t.Errorf("cookie = %+v", c)
	}
	mine := c.Name + "=" + c.Value
	if got, _ := send(t, "GET", srv.URL+"/api/state", "", "", "Cookie", mine); got != 200 {
		t.Errorf("ログイン後: %d", got)
	}
	if got, _ := send(t, "GET", srv.URL+"/api/state", "", "", "Cookie", cookie(srv.URL, viewerToken)); got != 401 {
		t.Errorf("ログインし直す前のセッションが残っている: %d", got)
	}
	session := func(cookie string) string {
		req, _ := http.NewRequest("GET", srv.URL+"/api/session", nil)
		req.Header.Set("Cookie", cookie)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var v json.RawMessage
		json.NewDecoder(res.Body).Decode(&v)
		return string(v)
	}
	if got := session(mine); got != `{"user":{"name":"viewer","role":"viewer"}}` {
		t.Errorf("session = %s", got)
	}
	if got, _ := send(t, "POST", srv.URL+"/api/logout", "", "", "Cookie", mine); got != 204 {
		t.Errorf("logout = %d", got)
	}
	if got := session(mine); got != `{"user":null}` {
		t.Errorf("ログアウト後の session = %s", got)
	}
	if got, _ := send(t, "GET", srv.URL+"/api/state", "", "", "Cookie", mine); got != 401 {
		t.Errorf("ログアウト後: %d", got)
	}
	// 利用者名の有無を応答から区別できない
	r1, m1 := login(t, srv.URL, "admin", "wrong")
	r2, m2 := login(t, srv.URL, "<script>alert(1)</script>", "wrong")
	if r1.StatusCode != 401 || r2.StatusCode != 401 || m1 != m2 || strings.Contains(m2, "script") || len(r1.Cookies()) != 0 {
		t.Errorf("失敗時の応答: %d %q / %d %q", r1.StatusCode, m1, r2.StatusCode, m2)
	}
}

func TestLoginFailuresAreLimited(t *testing.T) {
	var offset atomic.Int64
	base := time.Now()
	a := testAuth(t, t.TempDir(), func() time.Time { return base.Add(time.Duration(offset.Load())) })
	// 並行して試しても、上限より多くは照合しない
	var wrong, limited atomic.Int32
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			switch _, err := a.Login("admin", "wrong", ""); {
			case errors.Is(err, errLogin):
				wrong.Add(1)
			case errors.Is(err, errTooManyLogins):
				limited.Add(1)
			}
		})
	}
	wg.Wait()
	if wrong.Load() != maxLoginFailures || limited.Load() != 40-maxLoginFailures {
		t.Fatalf("照合 %d回, 制限 %d回", wrong.Load(), limited.Load())
	}
	if _, err := a.Login("admin", testPassword, ""); !errors.Is(err, errTooManyLogins) {
		t.Fatalf("制限中: %v", err)
	}
	if _, err := a.Login("viewer", testPassword, ""); err != nil {
		t.Fatalf("別の利用者まで制限された: %v", err)
	}
	offset.Store(int64(loginLock) - 1)
	if _, err := a.Login("admin", testPassword, ""); !errors.Is(err, errTooManyLogins) {
		t.Fatalf("解除の直前: %v", err)
	}
	offset.Store(int64(loginLock))
	if _, err := a.Login("admin", testPassword, ""); err != nil {
		t.Fatalf("解除後: %v", err)
	}
	if _, err := a.Login("admin", "wrong", ""); !errors.Is(err, errLogin) {
		t.Fatalf("成功後は数え直す: %v", err)
	}
	for range 100 {
		a.Login(fmt.Sprint(offset.Add(int64(loginLock))), "x", "")
	}
	if len(a.failures) > 2 {
		t.Errorf("失敗の記録が増え続ける: %d件", len(a.failures))
	}
}

// 有効なCookieが付いていても、別のサイトや別のポートのページからの操作は拒否する。
func TestCrossSiteRequestsAreRejected(t *testing.T) {
	srv, m, _ := newTestServer(t)
	for name, h := range map[string][]string{
		"別オリジン":      {"Origin", "https://evil.example"},
		"別ポート":       {"Origin", "http://127.0.0.1:1"},
		"null":       {"Origin", "null"},
		"別サイト":       {"Sec-Fetch-Site", "cross-site"},
		"同じサイトの別ポート": {"Sec-Fetch-Site", "same-site"},
	} {
		h = append(h, "Cookie", cookie(srv.URL, adminToken))
		for path, body := range map[string]string{
			"/api/simulator": `{"deviceId":"D-01","mode":"down"}`,
			"/api/readings":  `{"deviceId":"D-01","temperature":90}`,
			"/api/logout":    "",
			"/api/login":     `{"username":"viewer","password":"` + testPassword + `"}`,
		} {
			if got, _ := send(t, "POST", srv.URL+path, "application/json", body, h...); got != 403 {
				t.Errorf("%s %s: status = %d, want 403", name, path, got)
			}
		}
	}
	// HTMLのフォームで送れる形式は受け付けない
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
		if got, _ := send(t, "POST", srv.URL+"/api/simulator", ct, `{"deviceId":"D-01","mode":"down"}`); got != 415 {
			t.Errorf("%s: status = %d, want 415", ct, got)
		}
	}
	if d := m.p.find("D-01"); d.Mode != ModeNormal || d.LastSeen != 0 {
		t.Error("拒否した要求が反映された")
	}
	if got, _ := send(t, "GET", srv.URL+"/api/state", "", ""); got != 200 {
		t.Errorf("拒否したログアウトでセッションが消えた: %d", got)
	}
}

// 接続済みのSSEも、ログアウトと期限切れで終わり、その後の変更は届かない。
func TestStreamEndsWithSession(t *testing.T) {
	for name, end := range map[string]func(a *Auth, offset *atomic.Int64){
		"ログアウト": func(a *Auth, _ *atomic.Int64) { a.Logout(adminToken) },
		"期限切れ":  func(_ *Auth, offset *atomic.Int64) { offset.Store(int64(sessionTTL)) },
	} {
		t.Run(name, func(t *testing.T) {
			var offset atomic.Int64
			base := time.Now()
			m := newMonitor(defaultState(), &memStore{}, wallClock)
			a := testAuth(t, t.TempDir(), func() time.Time { return base.Add(time.Duration(offset.Load())) })
			srv := newServer(t, newHandler(m, a, t.TempDir()))
			s := openStream(t, srv)
			s.next(t)
			end(a, &offset)
			if err := m.Receive("D-01", ptr(88)); err != nil {
				t.Fatal(err)
			}
			for s.scan.Scan() {
				if strings.Contains(s.scan.Text(), "data:") {
					t.Fatal("無効になったセッションにデータを送った")
				}
			}
			if s.scan.Err() != nil {
				t.Fatal(s.scan.Err())
			}
		})
	}
}

func TestAuthFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	a, issued, err := openAuth(dir, time.Now)
	if err != nil || len(issued) != 2 || issued["admin"] == issued["viewer"] || len(issued["admin"]) < 16 {
		t.Fatalf("初回の発行: %v %v", issued, err)
	}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	token, err := a.Login("admin", issued["admin"], "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Login("admin", issued["viewer"], ""); !errors.Is(err, errLogin) {
		t.Fatalf("別の利用者のパスワード: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{issued["admin"], issued["viewer"], token, a.deviceToken} {
		if strings.Contains(string(b), secret) {
			t.Error("パスワードまたはトークンがそのまま保存された")
		}
	}
	// 再起動後もセッションは有効。パスワードは再発行しない
	a, issued, err = openAuth(dir, time.Now)
	if err != nil || issued != nil {
		t.Fatalf("2回目: %v %v", issued, err)
	}
	req, _ := http.NewRequest("GET", "http://127.0.0.1:1/", nil)
	req.Header.Set("Cookie", cookie("http://127.0.0.1:1", token))
	if name, role := a.identify(req); name != "admin" || role != RoleAdmin {
		t.Errorf("再起動後の権限 = %q %q", name, role)
	}
	if err := a.Logout(token); err != nil {
		t.Fatal(err)
	}
	if a, _, _ = openAuth(dir, time.Now); len(a.data.Sessions) != 0 {
		t.Error("ログアウトが保存されていない")
	}
	for range maxSessions + 5 {
		a.data.Users[0].Iterations, a.data.Users[0].Hash = 1, hashPassword("x", a.data.Users[0].Salt, 1)
		if _, err := a.Login("admin", "x", ""); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(a.data.Sessions); n != maxSessions {
		t.Errorf("セッション = %d件", n)
	}

	for name, body := range map[string]string{
		"空":            "",
		"null":         "null",
		"利用者なし":        `{"users":[]}`,
		"管理者なし":        strings.Replace(string(b), `"role":"admin"`, `"role":"viewer"`, 1),
		"不正な権限":        strings.Replace(string(b), `"role":"viewer"`, `"role":"device"`, 1),
		"名前の重複":        strings.Replace(string(b), `"name":"viewer"`, `"name":"admin"`, 1),
		"計算回数が0":       strings.Replace(string(b), `"iterations":600000`, `"iterations":0`, 1),
		"計算回数が過大":      strings.Replace(string(b), `"iterations":600000`, `"iterations":2000000000`, 1),
		"不明な利用者のセッション": strings.Replace(string(b), `"user":"admin"`, `"user":"x"`, 1),
	} {
		if body == string(b) {
			t.Fatalf("%s: テストデータを変更できていない", name)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := openAuth(dir, time.Now); err == nil || !strings.Contains(err.Error(), "元のファイルは変更していません") {
			t.Errorf("%s: err = %v", name, err)
		}
		if got, _ := os.ReadFile(path); string(got) != body {
			t.Errorf("%s: 原本が変わった", name)
		}
	}
}

func TestLoginStoreFailure(t *testing.T) {
	dir := t.TempDir()
	a := testAuth(t, dir, time.Now)
	n := len(a.data.Sessions)
	if err := os.Mkdir(a.path+".tmp", 0o700); err != nil { // 書き込みを失敗させる
		t.Fatal(err)
	}
	if _, err := a.Login("admin", testPassword, ""); err == nil || len(a.data.Sessions) != n {
		t.Errorf("保存できないログインが成功した: %v", err)
	}
	if err := a.Logout(adminToken); err == nil {
		t.Error("保存の失敗が報告されない")
	}
	req, _ := http.NewRequest("GET", "http://127.0.0.1:1/", nil)
	req.Header.Set("Cookie", cookie("http://127.0.0.1:1", adminToken))
	if _, role := a.identify(req); role != "" {
		t.Error("保存に失敗してもログアウトは有効でなければならない")
	}
}

func TestConcurrentSessions(t *testing.T) {
	srv, _, _ := newTestServer(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 5 {
				res, msg := login(t, srv.URL, []string{"admin", "viewer"}[i%2], testPassword)
				if res.StatusCode != 204 {
					t.Error(res.StatusCode, msg)
					return
				}
				c := res.Cookies()[0]
				mine := c.Name + "=" + c.Value
				if got, _ := send(t, "GET", srv.URL+"/api/state", "", "", "Cookie", mine); got != 200 {
					t.Error("state", got)
				}
				if got, _ := send(t, "POST", srv.URL+"/api/logout", "", "", "Cookie", mine); got != 204 {
					t.Error("logout", got)
				}
				if got, _ := send(t, "GET", srv.URL+"/api/state", "", "", "Cookie", mine); got != 401 {
					t.Error("ログアウト後", got)
				}
			}
		})
	}
	wg.Wait()
}
