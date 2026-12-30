package main

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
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
	RoleAdmin  Role = "admin"  // 管理者：閲覧とすべての操作、利用者の管理、操作の記録の閲覧
	RoleViewer Role = "viewer" // 閲覧者：閲覧と、自分のパスワード・既読の変更だけ
	RoleDevice Role = "device" // 機器：温度とハートビートの送信だけ（devices.go）。利用者には割り当てない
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
	Disabled   bool   `json:"disabled,omitempty"` // 失効。記録に残る名前を別人が使わないよう、削除はしない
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
	Seq      int64     `json:"seq"` // 最後に採番した Audit.Seq
	// Pending は、まだ journal.jsonl に移していない操作の記録。変更と同じファイルに同時に保存することで、
	// 途中で終了しても「変更だけ」「記録だけ」が残らないようにする。移し終えたものが残っていても、Seq で読み飛ばす。
	Pending []Audit `json:"pending,omitempty"`
	// DeviceKeys は、架空クライアントが送信する機器。ここにない機器は、内蔵シミュレーターが送信する
	DeviceKeys []DeviceKey `json:"deviceKeys,omitempty"`
}

// Auth は利用者とセッションを管理する。公開メソッドは並行して呼び出せる。
type Auth struct {
	path        string
	clock       func() time.Time
	deviceToken string // 内蔵シミュレーター用。起動ごとに変わり、保存しない

	mu     sync.Mutex
	data   authData
	record func(Audit) error // 操作の記録先。attach で設定する
	// unsaved は、動作中の内容が auth.json に保存できていないことを示す（保存に失敗したログアウト）
	unsaved bool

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
	return User{Name: name, Role: role, Salt: salt, Iterations: iterations, Hash: hashPassword(password, salt, iterations)}
}

// newPassword は約80ビットの乱数のパスワードを作る。
func newPassword() string { return rand.Text()[:16] }

// openAuth は利用者を読み込む。openStore で保存先をロックしてから呼ぶ。ファイルは変更しない。
// 初回は管理者と閲覧者を作り、発行したパスワードを返す。呼び出し元は save で保存する。パスワードはどこにも保存しない。
func openAuth(dir string, clock func() time.Time) (a *Auth, issued map[string]string, err error) {
	a = &Auth{
		path: filepath.Join(dir, "auth.json"), clock: clock,
		deviceToken: rand.Text(), failures: map[string]loginFailures{},
	}
	d, err := readAuth(a.path, false)
	if err != nil {
		return nil, nil, err
	}
	if d == nil {
		issued = map[string]string{}
		for _, v := range []struct {
			name string
			role Role
		}{{"admin", RoleAdmin}, {"viewer", RoleViewer}} {
			issued[v.name] = newPassword()
			a.data.Users = append(a.data.Users, newUser(v.name, v.role, issued[v.name], passwordIterations))
		}
		return a, issued, nil
	}
	a.data = *d
	return a, nil, nil
}

// readAuth は auth.json を読んで検証する。ファイルがなければ nil を返す。legacy なら以前の版の形式として読む。
func readAuth(path string, legacy bool) (*authData, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d := &authData{}
	if err := unwrap(path, b, legacy, d); err != nil {
		return nil, err
	}
	if err := d.validate(); err != nil {
		return nil, corrupt(path, err)
	}
	return d, nil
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
		admin = admin || u.Role == RoleAdmin && !u.Disabled
	}
	if !admin {
		return errors.New("有効な管理者がいません")
	}
	for i, s := range d.Sessions {
		if len(s.TokenHash) != 2*sha256.Size || !names[s.User] || !validTime(s.ExpiresAt) {
			return fmt.Errorf("sessions[%d] が不正です", i)
		}
	}
	var last int64
	for i, p := range d.Pending {
		p.ID = 1 // 移すときに採番する
		if err := p.validate(); err != nil {
			return fmt.Errorf("pending[%d]: %w", i, err)
		}
		if p.Seq <= last || p.Seq > d.Seq {
			return fmt.Errorf("pending[%d] の番号（%d）が不正です", i, p.Seq)
		}
		last = p.Seq
	}
	if d.Seq < 0 {
		return errors.New("seq が負の値です")
	}
	return validateDeviceKeys(d.DeviceKeys)
}

// save は mu を保持した状態、または他から参照される前に呼ぶ。
func (a *Auth) save() error {
	b, err := wrap(a.data)
	if err == nil {
		err = replaceFile(a.path, b)
	}
	if err == nil {
		a.unsaved = false
	}
	return err
}

// attach は操作の記録先を設定し、前回の終了までに移せなかった記録を移す。
func (a *Auth) attach(record func(Audit) error) {
	a.mu.Lock()
	a.record = record
	a.mu.Unlock()
	a.Flush()
}

// Flush は、保存先の一時的な失敗で移せなかった操作の記録を移す。定期的に呼び出す。
func (a *Auth) Flush() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flush()
}

// 以下の enqueue、flush、commit、user、session は、mu を保持した状態で呼ぶ。

func (a *Auth) enqueue(v Audit) {
	a.data.Seq++
	v.Seq, v.At = a.data.Seq, a.clock().UnixMilli()
	a.data.Pending = append(a.data.Pending, v)
}

func (a *Auth) flush() {
	// auth.json より先に記録だけが進むと、再起動時に auth.json が古いものとして拒否される
	if a.unsaved && a.save() != nil {
		return
	}
	for a.record != nil && len(a.data.Pending) > 0 {
		if a.record(a.data.Pending[0]) != nil {
			return // 記録は残っている。次の操作か Flush で再試行する
		}
		a.data.Pending = a.data.Pending[1:]
	}
}

// commit は変更と操作の記録を1回の書き込みで保存する。失敗した場合はどちらも残さない。
func (a *Auth) commit(v Audit, change func(d *authData)) error {
	before := a.data
	a.data.Users = slices.Clone(before.Users)
	a.data.Sessions = slices.Clone(before.Sessions)
	a.data.Pending = slices.Clone(before.Pending)
	change(&a.data)
	a.enqueue(v)
	if err := a.save(); err != nil {
		a.data = before
		log.Printf("利用者情報の保存に失敗しました: %v", err)
		return err
	}
	a.flush()
	return nil
}

func (a *Auth) user(name string) *User {
	for i := range a.data.Users {
		if a.data.Users[i].Name == name {
			return &a.data.Users[i]
		}
	}
	return nil
}

// verify はパスワードを確認し、その時点の利用者の情報を返す。
// 時間のかかる計算の間は mu を保持しないため、呼び出し元は mu を取得した後に current で変更の有無を確認する。
func (a *Auth) verify(name, password string) (User, error) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	now := a.clock()
	a.mu.Lock()
	target, key := a.data.Users[0], "" // 存在しない名前はまとめて数え、記録が増え続けないようにする
	if u := a.user(name); u != nil {
		target, key = *u, name
	}
	a.mu.Unlock()
	f := a.failures[key]
	if f.count >= maxLoginFailures && now.Sub(f.last) < loginLock {
		return User{}, errTooManyLogins
	}
	// 存在しない名前や無効な利用者でも同じ計算をして、応答時間から有無を推測できないようにする
	match := subtle.ConstantTimeCompare(hashPassword(password, target.Salt, target.Iterations), target.Hash) == 1
	if key == "" || target.Disabled || !match {
		f = loginFailures{f.count + 1, now}
		a.failures[key] = f
		if f.count == maxLoginFailures { // 成功するまで繰り返さず、認証なしで記録を増やせないようにする
			a.mu.Lock()
			if a.record != nil {
				_ = a.record(Audit{At: now.UnixMilli(), Action: ActLoginLocked, Target: key})
			}
			a.mu.Unlock()
		}
		return User{}, errLogin
	}
	delete(a.failures, key)
	return target, nil
}

// current は、verify の後に利用者が無効になったり、パスワードが変わったりしていないかを返す。
func (a *Auth) current(u User) bool {
	now := a.user(u.Name)
	return now != nil && !now.Disabled && bytes.Equal(now.Hash, u.Hash)
}

// Login は新しいセッションのトークンを返す。oldToken のセッションは無効にする。
func (a *Auth) Login(name, password, oldToken string) (string, error) {
	u, err := a.verify(name, password)
	if err != nil {
		return "", err
	}
	token, old := rand.Text(), hashToken(oldToken)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.current(u) {
		return "", errLogin
	}
	now := a.clock()
	err = a.commit(Audit{Actor: u.Name, Action: ActLogin}, func(d *authData) {
		d.Sessions = slices.DeleteFunc(d.Sessions, func(s Session) bool {
			return s.TokenHash == old || s.ExpiresAt <= now.UnixMilli()
		})
		if n := len(d.Sessions) - maxSessions + 1; n > 0 {
			d.Sessions = d.Sessions[n:] // 古い順に並んでいる
		}
		d.Sessions = append(d.Sessions, Session{hashToken(token), u.Name, now.Add(sessionTTL).UnixMilli()})
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// Logout はセッションを無効にする。保存に失敗しても、動作中のサーバーでは無効のままにする。
func (a *Auth) Logout(token string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	h := hashToken(token)
	i := slices.IndexFunc(a.data.Sessions, func(s Session) bool { return s.TokenHash == h })
	if i < 0 {
		return nil
	}
	name := a.data.Sessions[i].User
	a.data.Sessions = slices.Delete(slices.Clone(a.data.Sessions), i, i+1)
	a.enqueue(Audit{Actor: name, Action: ActLogout})
	a.unsaved = true
	if err := a.save(); err != nil {
		return err // Flush で再試行する
	}
	a.flush()
	return nil
}

// EndSessions は全利用者のログインを終える。控えに含まれる、すでに終えたログインを使えなくするために使う。
func (a *Auth) EndSessions() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.commit(Audit{Action: ActSessionsEnd}, func(d *authData) { d.Sessions = nil })
}

// session は、有効なセッションの利用者を返す。なければ nil を返す。
func (a *Auth) session(token string) *User {
	if token == "" {
		return nil
	}
	h, now := hashToken(token), a.clock().UnixMilli()
	for _, s := range a.data.Sessions {
		if s.TokenHash == h && now < s.ExpiresAt {
			if u := a.user(s.User); u != nil && !u.Disabled {
				return u
			}
		}
	}
	return nil
}

// identify は要求元の現在の権限を返す。認証されていない場合、Role は空になる。
// RoleDevice の name は機器IDで、内蔵シミュレーターなら空になる。
func (a *Auth) identify(r *http.Request) (name string, role Role) {
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		if id, ok := a.deviceFor(token); ok {
			return id, RoleDevice
		}
		return "", ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if u := a.session(sessionToken(r)); u != nil {
		return u.Name, u.Role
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

// authorize は要求元の権限を確認する。権限がなければエラー応答を書き込んで false を返す。
func (a *Auth) authorize(w http.ResponseWriter, r *http.Request, roles []Role) (name string, ok bool) {
	name, role := a.identify(r)
	switch {
	case role == "":
		writeJSONError(w, http.StatusUnauthorized, "ログインしてください")
	case !slices.Contains(roles, role):
		writeJSONError(w, http.StatusForbidden, errForbidden.Error())
	default:
		return name, true
	}
	return "", false
}

// require は、指定した権限の要求だけを next に渡す。
func (a *Auth) require(next http.HandlerFunc, roles ...Role) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.authorize(w, r, roles); ok {
			next(w, r)
		}
	}
}

// action は本文を読み取り、要求元の利用者名とともに do へ渡す。do が返した値は JSON で返し、nil なら 204 を返す。
// 本文の受信中に権限が変わることがあるため、受信後にもう一度確認する。
func action[T any](a *Auth, do func(r *http.Request, name string, v T) (any, error), roles ...Role) http.HandlerFunc {
	return a.require(func(w http.ResponseWriter, r *http.Request) {
		var v T
		if !decode(w, r, &v) {
			return
		}
		name, ok := a.authorize(w, r, roles)
		if !ok {
			return
		}
		switch out, err := do(r, name, v); {
		case err != nil:
			writeError(w, err)
		case out == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			writeJSON(w, out)
		}
	}, roles...)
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
	if err != nil {
		writeError(w, err)
		return
	}
	setSessionCookie(w, r, token)
	w.WriteHeader(http.StatusNoContent)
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
	writeJSON(w, v)
}
