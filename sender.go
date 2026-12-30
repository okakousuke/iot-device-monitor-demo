package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// maxUnsent は、送れない間に保管する測定の件数。サーバーが機器ごとに保持する件数に合わせる。
const maxUnsent = maxHistory

// sender は1台の機器として測定を送る。内蔵シミュレーターと架空クライアントが、同じものを使う。
// 送れなかった測定は保管し、次の flush で古い順に、同じ番号のまま送り直す。
// 送信を待つ間も測定を続けられるよう、add は flush と並行して呼べる。flush は1つずつ呼ぶ。
type sender struct {
	client  *http.Client
	baseURL string
	device  string
	key     string
	now     func() time.Time

	session int64 // 0 はまだ接続していない。flush だけが使う

	mu     sync.Mutex
	seq    int64
	unsent []measurement
}

type measurement struct {
	seq         int64
	at          time.Time // 経過時間だけに使う。Goが内部に持つ単調時計で測るため、時計を合わせ直しても変わらない
	temperature *float64
}

// newLocalClient は、プロキシを使わず、転送にも従わないHTTPクライアントを返す。接続キーをほかへ送らないため。
func newLocalClient() *http.Client {
	return &http.Client{
		Timeout: 2 * time.Second, Transport: &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// add は測定（temp が nil ならハートビート）に番号を付けて保管する。上限を超えたら古いものから捨てる。
// 捨てた番号は飛んだままになるため、サーバーが欠損として数える。
func (s *sender) add(temp *float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if temp == nil && len(s.unsent) > 0 {
		return // 未送信の測定が届けば、通信していることは伝わる
	}
	s.seq++
	s.unsent = append(s.unsent, measurement{s.seq, s.now(), temp})
	if n := len(s.unsent) - maxUnsent; n > 0 {
		s.unsent = s.unsent[n:]
	}
}

// next は最も古い未送信の測定を返す。sent は送り終えた番号で、残っていれば先に取り除く。
func (s *sender) next(sent int64) (m measurement, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.unsent) > 0 && s.unsent[0].seq == sent { // 送信中に上限を超えて、すでに捨てられている場合もある
		s.unsent = s.unsent[1:]
	}
	if len(s.unsent) == 0 {
		return m, false
	}
	return s.unsent[0], true
}

// flush は、必要なら接続を始めてから、保管している測定を古い順にすべて送る。失敗したら残りを保管したまま返す。
func (s *sender) flush(ctx context.Context) error {
	if s.session == 0 {
		var v struct {
			Session int64 `json:"session"`
		}
		if err := s.post(ctx, "/api/device/session", map[string]any{"deviceId": s.device}, &v); err != nil {
			return err
		}
		if v.Session < 1 {
			return errors.New("接続の番号を受け取れませんでした")
		}
		s.session = v.Session
	}
	for m, ok := s.next(0); ok; m, ok = s.next(m.seq) {
		if age := max(0, s.now().Sub(m.at).Milliseconds()); age <= maxAgeMs {
			body := map[string]any{"deviceId": s.device, "session": s.session, "seq": m.seq, "ageMs": age}
			if m.temperature != nil {
				body["temperature"] = *m.temperature
			}
			// 応答だけが失われた場合、再送した番号は反映済みとして無視される。どちらも送り終えたものとして扱う。
			if err := s.post(ctx, "/api/device/telemetry", body, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// refusal は、サーバーが要求を受け付けなかったことを示すエラー。
type refusal struct {
	status  int
	message string
}

func (e refusal) Error() string { return fmt.Sprintf("%d %s", e.status, e.message) }

// permanent は、同じ要求を繰り返しても成功しないかどうかを返す。
func permanent(err error) bool {
	var r refusal
	return errors.As(err, &r) && r.status < 500 && r.status != http.StatusRequestTimeout && r.status != http.StatusTooManyRequests
}

func (s *sender) post(ctx context.Context, path string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.key)
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if b, err = io.ReadAll(io.LimitReader(res.Body, maxBody)); err != nil { // 読み終えて、接続を使い回せるようにする
		return err
	}
	if res.StatusCode != http.StatusOK {
		var v struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &v) // 説明がなくても、番号だけで判断できる
		return refusal{res.StatusCode, v.Error}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}
