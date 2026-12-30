package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"time"
)

const (
	maxBody        = 1024
	maxStreams     = 50              // SSEの同時接続数の上限
	streamInterval = 2 * time.Second // 変更がなくても送信する間隔（画面側の切断検知に使う）
	streamDeadline = 10 * time.Second
)

// Snapshot は画面に渡す全状態。項目の順は Now、Common、Personal で、JSONの項目の順も同じになる。
type Snapshot struct {
	Now int64 `json:"now"`
	Common
	Personal
}

// Common は全利用者で同じ部分。閲覧者に見せてよい項目だけを置く。
type Common struct {
	StartedAt int64     `json:"startedAt"`
	Limits    Limits    `json:"limits"`
	Devices   []*Device `json:"devices"`
	Events    []Event   `json:"events"`
	Notices   []Notice  `json:"notices"`
}

// Personal は受け取る利用者によって異なる部分。
type Personal struct {
	User Viewer `json:"user"`
	// ReadThrough は、この利用者が既読にした最後の通知ID
	ReadThrough int64 `json:"readThrough"`
	// AuditID は最新の操作の記録ID。画面が記録の追加を知るために使い、管理者にだけ渡す
	AuditID int64 `json:"auditId,omitempty"`
	// Clients は、内蔵シミュレーターではなく架空クライアントが送信する機器
	Clients []string `json:"clients"`
}

// Viewer は画面を見ている利用者。
type Viewer struct {
	Name string `json:"name"`
	Role Role   `json:"role"`
}

type Limits struct {
	WarningTemp      float64 `json:"warningTemp"`
	MissingAfterMs   int64   `json:"missingAfterMs"`
	OfflineAfterMs   int64   `json:"offlineAfterMs"`
	NoticeCooldownMs int64   `json:"noticeCooldownMs"`
}

// SnapshotJSON は、利用者 u に渡す現在の全状態をJSONで返す。clients は架空クライアントが送信する機器。
func (m *Monitor) SnapshotJSON(u Viewer, clients []string) ([]byte, error) {
	return m.appendSnapshot(nil, u, clients)
}

// view は、1回のロックの中で、同じ時点の時刻、共通部分のJSON、利用者ごとの部分をそろえて返す。
// 共通部分のJSONがなければ、ここで1回だけ作る。返す common は共有しているため、読み取りだけに使う。
func (m *Monitor) view(u Viewer, clients []string) (now int64, common []byte, p Personal, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now = m.now()
	if m.common == nil {
		b, err := json.Marshal(Common{
			StartedAt: m.startedAt, Limits: Limits{warningTemp, missingAfterMs, offlineAfterMs, noticeCooldownMs},
			Devices: m.p.Devices, Events: m.p.Events, Notices: m.p.Notices,
		})
		if err != nil {
			return 0, nil, p, err // 何も残さず、次の要求で作り直す
		}
		m.common = b
	}
	p = Personal{User: u, ReadThrough: m.p.Reads[u.Name], Clients: clients}
	if u.Role == RoleAdmin {
		p.AuditID = m.p.AuditID
	}
	return now, m.common, p, nil
}

// appendSnapshot は dst の後ろに、利用者 u に渡す全状態のJSONを加える。失敗した場合は dst をそのまま返す。
func (m *Monitor) appendSnapshot(dst []byte, u Viewer, clients []string) ([]byte, error) {
	now, common, p, err := m.view(u, clients)
	if err != nil {
		return dst, err
	}
	own, err := json.Marshal(p)
	if err != nil {
		return dst, err
	}
	// 共有している common は append の書き込み先にせず、dst へ写すだけにする
	b := strconv.AppendInt(append(dst, `{"now":`...), now, 10)
	b = append(append(b, ','), common[1:len(common)-1]...) // 外側の { } を除く
	return append(append(b, ','), own[1:]...), nil
}

// snapshotFor は、要求元の利用者に渡す全状態を dst の後ろに加えて返す。閲覧できない場合は errForbidden を返す。
// 作成中に権限が変わった場合は作り直し、失効や降格の後に生じた変更が、以前の権限で届かないようにする。
// 作り直すときと失敗したときは、dst を元の長さに戻す。
func snapshotFor(dst []byte, m *Monitor, auth *Auth, r *http.Request) ([]byte, error) {
	start := len(dst)
	for {
		name, role := auth.identify(r)
		if role != RoleAdmin && role != RoleViewer {
			return dst[:start], errForbidden
		}
		b, err := m.appendSnapshot(dst[:start], Viewer{name, role}, auth.clients())
		if err != nil {
			return dst[:start], err
		}
		if n, now := auth.identify(r); n == name && now == role {
			return b, nil
		}
		dst = b // 確保し直した領域を、次の作成でも使う。内容は送らずに捨てる
	}
}

func newHandler(m *Monitor, auth *Auth, publicDir string) http.Handler {
	auth.attach(m.Record)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/login", auth.handleLogin)
	mux.HandleFunc("POST /api/logout", auth.handleLogout)
	mux.HandleFunc("GET /api/session", auth.handleSession)
	mux.HandleFunc("POST /api/password", action(auth, func(r *http.Request, name string, v struct {
		Current string `json:"currentPassword"`
		New     string `json:"newPassword"`
	}) (any, error) {
		return nil, auth.ChangePassword(name, v.Current, v.New)
	}, RoleAdmin, RoleViewer))
	mux.HandleFunc("POST /api/readings", action(auth, func(_ *http.Request, _ string, v struct {
		DeviceID    string   `json:"deviceId"`
		Temperature *float64 `json:"temperature"`
	}) (any, error) {
		if v.Temperature == nil {
			return nil, errBadTemp
		}
		return nil, m.Receive(v.DeviceID, v.Temperature)
	}, RoleAdmin))
	mux.HandleFunc("POST /api/heartbeats", action(auth, func(_ *http.Request, _ string, v struct {
		DeviceID string `json:"deviceId"`
	}) (any, error) {
		return nil, m.Receive(v.DeviceID, nil)
	}, RoleAdmin))
	mux.HandleFunc("POST /api/simulator", action(auth, func(_ *http.Request, name string, v struct {
		DeviceID string `json:"deviceId"`
		Mode     Mode   `json:"mode"`
	}) (any, error) {
		if slices.Contains(auth.clients(), v.DeviceID) {
			return nil, errClientDevice
		}
		return nil, m.SetMode(v.DeviceID, v.Mode, name)
	}, RoleAdmin))
	mux.HandleFunc("POST /api/notices/read", action(auth, func(_ *http.Request, name string, v struct {
		Through int64 `json:"through"`
	}) (any, error) {
		return nil, m.MarkRead(name, v.Through)
	}, RoleAdmin, RoleViewer))
	auth.routes(mux)
	deviceRoutes(mux, m, auth)
	mux.HandleFunc("GET /api/audit", auth.require(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"audits": m.Audits()})
	}, RoleAdmin))
	mux.HandleFunc("GET /api/state", auth.require(func(w http.ResponseWriter, r *http.Request) {
		b, err := snapshotFor(nil, m, auth, r)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, json.RawMessage(b))
	}, RoleAdmin, RoleViewer))
	mux.HandleFunc("GET /api/events", auth.require(streamHandler(m, auth), RoleAdmin, RoleViewer))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeJSONError(w, http.StatusNotFound, "APIが見つからないか、メソッドが正しくありません")
	})
	files := http.FileServer(http.Dir(publicDir))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSONError(w, http.StatusMethodNotAllowed, "このメソッドは利用できません")
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
	return localOnly(http.NewCrossOriginProtection().Handler(mux))
}

func streamHandler(m *Monitor, auth *Auth) http.HandlerFunc {
	var streams atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		if streams.Add(1) > maxStreams {
			streams.Add(-1)
			writeJSONError(w, http.StatusServiceUnavailable, "同時接続数の上限に達しています")
			return
		}
		defer streams.Add(-1)
		changed, unsubscribe := m.Subscribe()
		defer unsubscribe()

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		rc := http.NewResponseController(w)
		// 画面が読み取らず送信が止まっている場合も、停止時はすぐに終える。
		defer context.AfterFunc(r.Context(), func() { _ = rc.SetWriteDeadline(time.Now()) })()
		tick := time.NewTicker(streamInterval)
		defer tick.Stop()
		fmt.Fprint(w, "retry: 2000\n\n")
		var buf []byte // この接続だけで使う送信用の領域。ほかの接続には渡さない
		for {
			// 接続中のログアウト、期限切れ、失効の後は、何も送らずに終える
			b, err := snapshotFor(append(buf[:0], "event: snapshot\ndata: "...), m, auth, r)
			if err != nil {
				return
			}
			buf = append(b, "\n\n"...)
			// 読み取らないクライアントで処理が止まり続けないよう、送信ごとに期限を設ける。
			// 期限を設定できない場合も送信は続けられるため、エラーは無視する。
			_ = rc.SetWriteDeadline(time.Now().Add(streamDeadline))
			if r.Context().Err() != nil { // 停止と入れ違いに期限を延ばした場合
				return
			}
			// 1件を1回の Write で送る。分けると、送信と失効の競合を調べる試験が働かなくなる
			if _, err := w.Write(buf); err != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-changed:
			case <-tick.C:
			}
		}
	}
}

// localOnly はローカル以外のHost名を拒否し（DNSリバインディング対策）、共通ヘッダーを付ける。
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host != "127.0.0.1" && host != "localhost" {
			writeJSONError(w, http.StatusForbidden, "ローカルホストからのみ利用できます")
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		next.ServeHTTP(w, r)
	})
}

// decode は本文を厳密に読み取る。失敗した場合はエラー応答を書き込んで false を返す。
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "Content-Type は application/json を指定してください")
		return false
	}
	// 本文の送信が途中で止まっている場合も、停止時はすぐに終える。
	defer context.AfterFunc(r.Context(), func() { _ = http.NewResponseController(w).SetReadDeadline(time.Now()) })()
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if _, err = dec.Token(); err == io.EOF {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("本文は%dバイト以内にしてください", maxBody))
		return false
	}
	writeJSONError(w, http.StatusBadRequest, "JSONの形式または項目が正しくありません")
	return false
}

func finish(w http.ResponseWriter, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errUnknownDevice), errors.Is(err, errUnknownUser):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errBadTemp), errors.Is(err, errBadMode), errors.Is(err, errBadNotice),
		errors.Is(err, errBadName), errors.Is(err, errBadRole), errors.Is(err, errBadDisabled),
		errors.Is(err, errBadPassword), errors.Is(err, errWrongPassword),
		errors.Is(err, errBadTelemetry), errors.Is(err, errBadSource), errors.Is(err, errBadLimit):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, errLogin):
		writeJSONError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, errForbidden):
		writeJSONError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, errUserExists), errors.Is(err, errTooManyUsers), errors.Is(err, errSelf),
		errors.Is(err, errSessionEnded), errors.Is(err, errClientDevice):
		writeJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errTooManyLogins):
		w.Header().Set("Retry-After", fmt.Sprint(int(loginLock.Seconds())))
		writeJSONError(w, http.StatusTooManyRequests, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, errStore.Error())
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
