package main

import (
	"net"
	"net/http"
	"sync"
)

// unusedConns は、接続しただけで要求をまだ受け取っていない接続を管理する。
//
// http.Server.Shutdown は、このような接続を最大5秒間、処理中とみなして待つ。ブラウザーの事前接続や、
// Goのクライアントが並行して張った予備の接続が残っていると、停止が期限切れになる。
// 待っても失われる処理はないため、停止を始めたら閉じる。
type unusedConns struct {
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	stopping bool
}

// track は http.Server.ConnState に設定する。
func (u *unusedConns) track(c net.Conn, state http.ConnState) {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case state != http.StateNew:
		delete(u.conns, c)
	case u.stopping:
		c.Close() // 停止の開始と入れ違いに受け付けた接続
	default:
		if u.conns == nil {
			u.conns = map[net.Conn]struct{}{}
		}
		u.conns[c] = struct{}{}
	}
}

func (u *unusedConns) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.stopping = true
	for c := range u.conns {
		c.Close()
	}
}
