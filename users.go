package main

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"unicode/utf8"
)

const (
	maxUsers         = 100 // 失効した利用者を含む
	minPasswordChars = 12
	maxPasswordBytes = 256
)

var (
	errForbidden     = errors.New("この操作をする権限がありません")
	errBadName       = errors.New("ユーザー名は、英小文字か数字で始まる32文字以内にしてください。英小文字、数字、「.」「_」「-」を使えます")
	errBadRole       = errors.New("role は admin / viewer のいずれかを指定してください")
	errBadDisabled   = errors.New("disabled は true か false を指定してください")
	errBadPassword   = fmt.Errorf("新しいパスワードは%d文字以上、%dバイト以内で、ユーザー名や現在のパスワードと違うものにしてください", minPasswordChars, maxPasswordBytes)
	errWrongPassword = errors.New("現在のパスワードが違います")
	errUnknownUser   = errors.New("登録されていない利用者です")
	errUserExists    = errors.New("このユーザー名はすでに使われています。失効した利用者の名前も使えません")
	errTooManyUsers  = fmt.Errorf("利用者は%d人まで登録できます", maxUsers)
	errSelf          = errors.New("自分の権限、有効・無効、パスワードの再発行は、ほかの管理者が操作してください")
)

var userName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// UserInfo は管理者に見せる利用者の情報。パスワードのハッシュは含めない。
type UserInfo struct {
	Name     string `json:"name"`
	Role     Role   `json:"role"`
	Disabled bool   `json:"disabled"`
	Sessions int    `json:"sessions"` // ログイン中の数
}

// ListUsers は利用者を登録順に返す。
func (a *Auth) ListUsers() []UserInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	n, now := map[string]int{}, a.clock().UnixMilli()
	for _, s := range a.data.Sessions {
		if now < s.ExpiresAt {
			n[s.User]++
		}
	}
	var out []UserInfo
	for _, u := range a.data.Users {
		out = append(out, UserInfo{u.Name, u.Role, u.Disabled, n[u.Name]})
	}
	return out
}

// admin は、token の利用者が現在も管理者であれば名前を返す。mu を保持した状態で呼ぶ。
// 変更と同じロックの中で確認するため、2人の管理者が互いを同時に失効させても、必ず1人は残る。
func (a *Auth) admin(token string) (string, error) {
	if u := a.session(token); u != nil && u.Role == RoleAdmin {
		return u.Name, nil
	}
	return "", errForbidden
}

// CreateUser は利用者を追加し、発行したパスワードを返す。パスワードは保存も記録もしない。
func (a *Auth) CreateUser(token, name string, role Role) (string, error) {
	if !userName.MatchString(name) {
		return "", errBadName
	}
	if role != RoleAdmin && role != RoleViewer {
		return "", errBadRole
	}
	password := newPassword()
	u := newUser(name, role, password, passwordIterations)
	a.mu.Lock()
	defer a.mu.Unlock()
	actor, err := a.admin(token)
	switch {
	case err != nil:
		return "", err
	case a.user(name) != nil:
		return "", errUserExists
	case len(a.data.Users) >= maxUsers:
		return "", errTooManyUsers
	}
	err = a.commit(Audit{Actor: actor, Action: ActUserCreate, Target: name, To: string(role)}, func(d *authData) {
		d.Users = append(d.Users, u)
	})
	if err != nil {
		return "", err
	}
	return password, nil
}

// manage は、管理者による別の利用者の変更を行う。change は変更後の情報と記録を返し、変更がなければ false を返す。
func (a *Auth) manage(token, name string, change func(u User) (User, Audit, bool)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	actor, err := a.admin(token)
	if err != nil {
		return err
	}
	before := a.user(name)
	if before == nil {
		return errUnknownUser
	}
	if name == actor {
		return errSelf
	}
	after, v, changed := change(*before)
	if !changed {
		return nil
	}
	v.Actor, v.Target = actor, name
	return a.commit(v, func(d *authData) { d.replace(after) })
}

// replace は利用者の情報を置き換える。権限だけの変更でなければ、その利用者の全セッションを終える。
func (d *authData) replace(u User) {
	i := slices.IndexFunc(d.Users, func(v User) bool { return v.Name == u.Name })
	if d.Users[i].Role == u.Role {
		d.Sessions = slices.DeleteFunc(d.Sessions, func(s Session) bool { return s.User == u.Name })
	}
	d.Users[i] = u
}

// SetRole は権限を変更する。ログイン中のセッションは続き、次の要求とSSEの送信から新しい権限になる。
func (a *Auth) SetRole(token, name string, role Role) error {
	if role != RoleAdmin && role != RoleViewer {
		return errBadRole
	}
	return a.manage(token, name, func(u User) (User, Audit, bool) {
		v := Audit{Action: ActUserRole, From: string(u.Role), To: string(role)}
		changed := u.Role != role
		u.Role = role
		return u, v, changed
	})
}

// SetDisabled は利用者を失効させるか、有効に戻す。失効させると全セッションを終える。
func (a *Auth) SetDisabled(token, name string, disabled bool) error {
	return a.manage(token, name, func(u User) (User, Audit, bool) {
		v := Audit{Action: ActUserEnable}
		if disabled {
			v.Action = ActUserDisable
		}
		changed := u.Disabled != disabled
		u.Disabled = disabled
		return u, v, changed
	})
}

// ResetPassword はパスワードを再発行し、その利用者の全セッションを終える。
func (a *Auth) ResetPassword(token, name string) (string, error) {
	password := newPassword()
	fresh := newUser(name, "", password, passwordIterations)
	err := a.manage(token, name, func(u User) (User, Audit, bool) {
		u.Salt, u.Iterations, u.Hash = fresh.Salt, fresh.Iterations, fresh.Hash
		return u, Audit{Action: ActPasswordReset}, true
	})
	if err != nil {
		return "", err
	}
	return password, nil
}

// ChangePassword は自分のパスワードを変更する。ほかの場所での利用を止めるため、この画面も含めて全セッションを終える。
func (a *Auth) ChangePassword(name, current, next string) error {
	if utf8.RuneCountInString(next) < minPasswordChars || len(next) > maxPasswordBytes || next == name || next == current {
		return errBadPassword
	}
	u, err := a.verify(name, current) // 失敗はログインと合わせて数える
	if errors.Is(err, errLogin) {
		return errWrongPassword
	}
	if err != nil {
		return err
	}
	fresh := newUser(name, "", next, passwordIterations)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.current(u) {
		return errWrongPassword // 確認している間に、再発行や失効があった
	}
	return a.commit(Audit{Actor: name, Action: ActPasswordChange}, func(d *authData) {
		v := *a.user(name)
		v.Salt, v.Iterations, v.Hash = fresh.Salt, fresh.Iterations, fresh.Hash
		d.replace(v)
	})
}

// routes は利用者を管理するAPIを登録する。すべて管理者だけが使える。
func (a *Auth) routes(mux *http.ServeMux) {
	type issued struct {
		Password string `json:"password"` // この応答でだけ渡す
	}
	issue := func(password string, err error) (any, error) {
		if err != nil {
			return nil, err
		}
		return issued{password}, nil
	}
	mux.HandleFunc("GET /api/users", a.require(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"users": a.ListUsers()})
	}, RoleAdmin))
	mux.HandleFunc("POST /api/users", action(a, func(r *http.Request, _ string, v struct {
		Username string `json:"username"`
		Role     Role   `json:"role"`
	}) (any, error) {
		return issue(a.CreateUser(sessionToken(r), v.Username, v.Role))
	}, RoleAdmin))
	mux.HandleFunc("POST /api/users/role", action(a, func(r *http.Request, _ string, v struct {
		Username string `json:"username"`
		Role     Role   `json:"role"`
	}) (any, error) {
		return nil, a.SetRole(sessionToken(r), v.Username, v.Role)
	}, RoleAdmin))
	mux.HandleFunc("POST /api/users/disabled", action(a, func(r *http.Request, _ string, v struct {
		Username string `json:"username"`
		Disabled *bool  `json:"disabled"`
	}) (any, error) {
		if v.Disabled == nil {
			return nil, errBadDisabled
		}
		return nil, a.SetDisabled(sessionToken(r), v.Username, *v.Disabled)
	}, RoleAdmin))
	mux.HandleFunc("POST /api/users/password", action(a, func(r *http.Request, _ string, v struct {
		Username string `json:"username"`
	}) (any, error) {
		return issue(a.ResetPassword(sessionToken(r), v.Username))
	}, RoleAdmin))
}
