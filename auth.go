package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Role は要求元の権限。
type Role string

const (
	RoleAdmin  Role = "admin"  // 管理者：閲覧とすべての操作
	RoleViewer Role = "viewer" // 閲覧者：閲覧だけ
	RoleDevice Role = "device" // 機器：温度とハートビートの送信だけ。利用者には割り当てない
)

const (
	passwordIterations = 600_000 // PBKDF2-HMAC-SHA256
	sessionTTL         = 8 * time.Hour
	maxSessions        = 100
	maxLoginFailures   = 5 // この回数続けて失敗したら、loginLock の間は受け付けない
	loginLock          = 30 * time.Second
)

var (
	errLogin         = errors.New("ユーザー名またはパスワードが違います")
	errTooManyLogins = fmt.Errorf("ログインの失敗が続いたため、%d秒ほど待ってからやり直してください", int(loginLock.Seconds()))
)

type User struct {
	Name       string `json:"name"`
	Role       Role   `json:"role"`
	Salt       []byte `json:"salt"`
	Iterations int    `json:"iterations"`
	Hash       []byte `json:"hash"`
}

// Session はログイン中の利用者。トークンそのものは保存せず、ハッシュだけを持つ。
type Session struct {
	TokenHash string `json:"tokenHash"`
	User      string `json:"user"`
	ExpiresAt int64  `json:"expiresAt"`
}

// authData は auth.json の中身。
type authData struct {
	Users    []User    `json:"users"`
	Sessions []Session `json:"sessions"`
}

// Auth は利用者とセッションを管理する。公開メソッドは並行して呼び出せる。
type Auth struct {
	path        string
	clock       func() time.Time
	deviceToken string // 内蔵シミュレーター用。起動ごとに変わり、保存しない

	mu   sync.Mutex
	data authData

	loginMu  sync.Mutex // ログインを1件ずつ処理し、並行した試行で回数制限を越えられないようにする
	failures map[string]loginFailures
}

type loginFailures struct {
	count int
	last  time.Time
}

func hashPassword(password string, salt []byte, iterations int) []byte {
	b, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		panic(err) // 鍵の長さが不正な場合だけ起こる
	}
	return b
}

func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func newUser(name string, role Role, password string, iterations int) User {
	salt := make([]byte, 16)
	rand.Read(salt)
	return User{name, role, salt, iterations, hashPassword(password, salt, iterations)}
}

// openAuth は利用者を読み込む。openStore で保存先をロックしてから呼ぶ。ファイルは変更しない。
// 初回は管理者と閲覧者を作り、発行したパスワードを返す。呼び出し元は save で保存する。パスワードはどこにも保存しない。
func openAuth(dir string, clock func() time.Time) (a *Auth, issued map[string]string, err error) {
	a = &Auth{
		path: filepath.Join(dir, "auth.json"), clock: clock,
		deviceToken: rand.Text(), failures: map[string]loginFailures{},
	}
	b, err := os.ReadFile(a.path)
	if errors.Is(err, fs.ErrNotExist) {
		issued = map[string]string{}
		for _, v := range []struct {
			name string
			role Role
		}{{"admin", RoleAdmin}, {"viewer", RoleViewer}} {
			issued[v.name] = rand.Text()[:16]
			a.data.Users = append(a.data.Users, newUser(v.name, v.role, issued[v.name], passwordIterations))
		}
		return a, issued, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(b, &a.data); err != nil {
		return nil, nil, corrupt(a.path, err)
	}
	if err := a.data.validate(); err != nil {
		return nil, nil, corrupt(a.path, err)
	}
	return a, nil, nil
}

func (d *authData) validate() error {
	names := map[string]bool{}
	admin := false
	for i, u := range d.Users {
		switch {
		case u.Name == "" || names[u.Name]:
			return fmt.Errorf("users[%d] の名前が空か、重複しています", i)
		case u.Role != RoleAdmin && u.Role != RoleViewer:
			return fmt.Errorf("users[%d] の権限 %q が不正です", i, u.Role)
		case len(u.Salt) < 16 || len(u.Hash) != sha256.Size || u.Iterations < 1 || u.Iterations > 10*passwordIterations:
			return fmt.Errorf("users[%d] のパスワード情報が不正です", i)
		}
		names[u.Name] = true
		admin = admin || u.Role == RoleAdmin
	}
	if !admin {
		return errors.New("管理者がいません")
	}
	for i, s := range d.Sessions {
		if len(s.TokenHash) != 2*sha256.Size || !names[s.User] || !validTime(s.ExpiresAt) {
			return fmt.Errorf("sessions[%d] が不正です", i)
		}
	}
	return nil
}

// save は mu を保持した状態、または他から参照される前に呼ぶ。
func (a *Auth) save() error {
	b, err := json.Marshal(a.data)
	if err != nil {
		return err
	}
	return replaceFile(a.path, b)
}

func (a *Auth) user(name string) *User {
	for i := range a.data.Users {
		if a.data.Users[i].Name == name {
			return &a.data.Users[i]
		}
	}
	return nil
}

// Login は新しいセッションのトークンを返す。oldToken のセッションは無効にする。
func (a *Auth) Login(name, password, oldToken string) (string, error) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	now := a.clock()
	u, key := a.user(name), name // 利用者の一覧は起動後に変わらない
	if u == nil {
		key = "" // 存在しない名前はまとめて数え、記録が増え続けないようにする
	}
	f := a.failures[key]
	if f.count >= maxLoginFailures && now.Sub(f.last) < loginLock {
		return "", errTooManyLogins
	}
	// 存在しない名前でも同じ計算をして、応答時間から有無を推測できないようにする
	target := u
	if target == nil {
		target = &a.data.Users[0]
	}
	match := subtle.ConstantTimeCompare(hashPassword(password, target.Salt, target.Iterations), target.Hash) == 1
	if u == nil || !match {
		a.failures[key] = loginFailures{f.count + 1, now}
		return "", errLogin
	}
	delete(a.failures, key)

	token := rand.Text()
	a.mu.Lock()
	defer a.mu.Unlock()
	before := a.data.Sessions
	old := hashToken(oldToken)
	sessions := slices.DeleteFunc(slices.Clone(before), func(s Session) bool {
		return s.TokenHash == old || s.ExpiresAt <= now.UnixMilli()
	})
	if n := len(sessions) - maxSessions + 1; n > 0 {
		sessions = sessions[n:] // 古い順に並んでいる
	}
	a.data.Sessions = append(sessions, Session{hashToken(token), u.Name, now.Add(sessionTTL).UnixMilli()})
	if err := a.save(); err != nil {
		a.data.Sessions = before
		return "", err
	}
	return token, nil
}

// Logout はセッションを無効にする。保存に失敗しても、動作中のサーバーでは無効のままにする。
func (a *Auth) Logout(token string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	h := hashToken(token)
	n := len(a.data.Sessions)
	a.data.Sessions = slices.DeleteFunc(slices.Clone(a.data.Sessions), func(s Session) bool { return s.TokenHash == h })
	if len(a.data.Sessions) == n {
		return nil
	}
	return a.save()
}

// identify は要求元の権限を返す。認証されていない場合、Role は空になる。
func (a *Auth) identify(r *http.Request) (name string, role Role) {
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		if subtle.ConstantTimeCompare([]byte(token), []byte(a.deviceToken)) == 1 {
			return "", RoleDevice
		}
		return "", ""
	}
	token := sessionToken(r)
	if token == "" {
		return "", ""
	}
	h, now := hashToken(token), a.clock().UnixMilli()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.data.Sessions {
		if s.TokenHash == h && now < s.ExpiresAt {
			if u := a.user(s.User); u != nil {
				return u.Name, u.Role
			}
		}
	}
	return "", ""
}

// cookieName はポートごとに別の名前にする。Cookieはポートを区別しないため、
// 同じPCで2つ起動したときに、互いのログインを上書きしないようにする。
func cookieName(r *http.Request) string {
	_, port, _ := net.SplitHostPort(r.Host)
	return "iot_session_" + port
}

func sessionToken(r *http.Request) string {
	c, err := r.Cookie(cookieName(r))
	if err != nil {
		return ""
	}
	return c.Value
}

// setSessionCookie はトークンをCookieに設定する。空なら削除する。
// HTTPのローカル接続だけで使うため、Secure は付けない。
func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	age := int(sessionTTL.Seconds())
	if token == "" {
		age = -1
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName(r), Value: token, Path: "/", MaxAge: age,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

// require は、指定した権限の要求だけを next に渡す。
func (a *Auth) require(next http.HandlerFunc, roles ...Role) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch _, role := a.identify(r); {
		case role == "":
			writeJSONError(w, http.StatusUnauthorized, "ログインしてください")
		case !slices.Contains(roles, role):
			writeJSONError(w, http.StatusForbidden, "この操作をする権限がありません")
		default:
			next(w, r)
		}
	}
}

func (a *Auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	var v struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decode(w, r, &v) {
		return
	}
	token, err := a.Login(v.Username, v.Password, sessionToken(r))
	switch {
	case errors.Is(err, errLogin):
		writeJSONError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, errTooManyLogins):
		w.Header().Set("Retry-After", fmt.Sprint(int(loginLock.Seconds())))
		writeJSONError(w, http.StatusTooManyRequests, err.Error())
	case err != nil:
		writeError(w, err)
	default:
		setSessionCookie(w, r, token)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request) {
	setSessionCookie(w, r, "")
	finish(w, a.Logout(sessionToken(r)))
}

// handleSession は、ログインしていなければ user を null で返す。
func (a *Auth) handleSession(w http.ResponseWriter, r *http.Request) {
	type user struct {
		Name string `json:"name"`
		Role Role   `json:"role"`
	}
	var v struct {
		User *user `json:"user"`
	}
	if name, role := a.identify(r); name != "" {
		v.User = &user{name, role}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}
