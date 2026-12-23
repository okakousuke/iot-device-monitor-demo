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
	"sync/atomic"
	"time"
)

const (
	maxBody        = 1024
	maxStreams     = 50              // SSEの同時接続数の上限
	streamInterval = 2 * time.Second // 変更がなくても送信する間隔（画面側の切断検知に使う）
	streamDeadline = 10 * time.Second
)

// Snapshot は画面に渡す全状態。
type Snapshot struct {
	Now       int64     `json:"now"`
	StartedAt int64     `json:"startedAt"`
	Limits    Limits    `json:"limits"`
	Devices   []*Device `json:"devices"`
	Events    []Event   `json:"events"`
	Notices   []Notice  `json:"notices"`
}

type Limits struct {
	WarningTemp      float64 `json:"warningTemp"`
	MissingAfterMs   int64   `json:"missingAfterMs"`
	OfflineAfterMs   int64   `json:"offlineAfterMs"`
	NoticeCooldownMs int64   `json:"noticeCooldownMs"`
}

// SnapshotJSON は現在の全状態をJSONで返す。
func (m *Monitor) SnapshotJSON() ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return json.Marshal(Snapshot{
		Now: m.now(), StartedAt: m.startedAt,
		Limits:  Limits{warningTemp, missingAfterMs, offlineAfterMs, noticeCooldownMs},
		Devices: m.p.Devices, Events: m.p.Events, Notices: m.p.Notices,
	})
}

func newHandler(m *Monitor, auth *Auth, publicDir string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/login", auth.handleLogin)
	mux.HandleFunc("POST /api/logout", auth.handleLogout)
	mux.HandleFunc("GET /api/session", auth.handleSession)
	mux.HandleFunc("POST /api/readings", auth.require(func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			DeviceID    string   `json:"deviceId"`
			Temperature *float64 `json:"temperature"`
		}
		if !decode(w, r, &v) {
			return
		}
		if v.Temperature == nil {
			writeError(w, errBadTemp)
			return
		}
		finish(w, m.Receive(v.DeviceID, v.Temperature))
	}, RoleAdmin, RoleDevice))
	mux.HandleFunc("POST /api/heartbeats", auth.require(func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			DeviceID string `json:"deviceId"`
		}
		if decode(w, r, &v) {
			finish(w, m.Receive(v.DeviceID, nil))
		}
	}, RoleAdmin, RoleDevice))
	mux.HandleFunc("POST /api/simulator", auth.require(func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			DeviceID string `json:"deviceId"`
			Mode     Mode   `json:"mode"`
		}
		if decode(w, r, &v) {
			finish(w, m.SetMode(v.DeviceID, v.Mode))
		}
	}, RoleAdmin))
	mux.HandleFunc("GET /api/state", auth.require(func(w http.ResponseWriter, r *http.Request) {
		b, err := m.SnapshotJSON()
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(b)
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
		for {
			// 接続中のログアウトや期限切れの後は、何も送らずに終える
			if _, role := auth.identify(r); role == "" {
				return
			}
			b, err := m.SnapshotJSON()
			if err != nil {
				return
			}
			// 読み取らないクライアントで処理が止まり続けないよう、送信ごとに期限を設ける。
			// 期限を設定できない場合も送信は続けられるため、エラーは無視する。
			_ = rc.SetWriteDeadline(time.Now().Add(streamDeadline))
			if r.Context().Err() != nil { // 停止と入れ違いに期限を延ばした場合
				return
			}
			if _, err := fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", b); err != nil {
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
	case errors.Is(err, errUnknownDevice):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errBadTemp), errors.Is(err, errBadMode):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, errStore.Error())
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
