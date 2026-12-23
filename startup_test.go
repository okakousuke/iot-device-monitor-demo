package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const tornLine = `{"seq":`

// writeDir は架空の保存データを置き、変更を検出できるように、すべての更新日時を過去にそろえる。
func writeDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, old := t.TempDir(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// listing は、保存先にある全ファイルの名前・更新日時・内容を返す。
func listing(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s %s %q\n", e.Name(), fi.ModTime().UTC().Format(time.RFC3339Nano), b)
	}
	return out.String()
}

// startAndStop は本番と同じ run で起動し、起動できたらすぐに止める。標準エラー出力の内容も返す。
func startAndStop(t *testing.T, dir string) (string, error) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stderr := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = stderr }()
	err = run(ctx, 0, dir, dir, false)
	b, readErr := os.ReadFile(f.Name())
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(b), err
}

func wantUnlocked(t *testing.T, dir string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := tryLock(f); err != nil {
		t.Fatalf("ロックが解放されていない: %v", err)
	}
}

// savedFiles は、まとめる前の journal.jsonl、まとめた後の state.json、正常な auth.json を返す。
func savedFiles(t *testing.T) (journal, state, auth string) {
	t.Helper()
	h := startAt(t, t.TempDir(), t0)
	h.store.limit = 4
	testAuth(t, h.dir, time.Now)
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(h.dir, name))
		if err != nil || len(b) == 0 {
			t.Fatalf("%s: %d バイト, %v", name, len(b), err)
		}
		return string(b)
	}
	for i := range 3 {
		mustReceive(t, h.Monitor, ptr(float64(40+i)))
	}
	journal = read("journal.jsonl")
	mustReceive(t, h.Monitor, ptr(43))
	return journal, read("state.json"), read("auth.json")
}

// auth.json の破損で起動を拒否する前に、journal.jsonl の末尾が消えた不具合の回帰テスト。
// どのファイルの破損で拒否しても、全ファイルの内容と更新日時が変わらず、ファイルも増えないことを確認する。
func TestRejectedStartupChangesNothing(t *testing.T) {
	journal, state, auth := savedFiles(t)
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"認証が破損、末尾が書きかけ":        {map[string]string{"auth.json": "{", "journal.jsonl": journal + tornLine}, "auth.json"},
		"認証だけが破損":              {map[string]string{"auth.json": "{", "journal.jsonl": journal}, "auth.json"},
		"認証が破損、全行がまとめ済み":       {map[string]string{"auth.json": "{", "state.json": state, "journal.jsonl": journal}, "auth.json"},
		"認証が破損、監視データなし":        {map[string]string{"auth.json": "{"}, "auth.json"},
		"認証の内容が不正、末尾が書きかけ":     {map[string]string{"auth.json": `{"users":[]}`, "journal.jsonl": journal + tornLine}, "auth.json"},
		"途中の行が破損、認証なし":         {map[string]string{"journal.jsonl": "x\n" + journal + tornLine}, "journal.jsonl"},
		"state.jsonが破損、認証なし":   {map[string]string{"state.json": "{", "journal.jsonl": journal + tornLine}, "state.json"},
		"journal.jsonlなし、認証なし": {map[string]string{"state.json": state}, "journal.jsonl"},
		"journalが破損、認証は正常":     {map[string]string{"journal.jsonl": "x\n", "auth.json": auth}, "journal.jsonl"},
	} {
		for _, ignored := range []bool{true, false} { // .gitignore がすでにある場合と、ない場合
			t.Run(fmt.Sprintf("%s、除外設定=%v", name, ignored), func(t *testing.T) {
				files := maps.Clone(tc.files)
				files["lock"] = ""
				if ignored {
					files[".gitignore"] = "*\n"
				}
				dir := writeDir(t, files)
				before := listing(t, dir)
				for range 2 {
					stderr, err := startAndStop(t, dir)
					if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "元のファイルは変更していません") {
						t.Fatalf("err = %v, want %q", err, tc.want)
					}
					if strings.Contains(stderr, "初期パスワード") {
						t.Error("拒否したのに初期パスワードを表示した")
					}
					if got := listing(t, dir); got != before {
						t.Fatalf("拒否の前に保存先が変わった\n got %s\nwant %s", got, before)
					}
					wantUnlocked(t, dir)
				}
			})
		}
	}
}

// 破損した auth.json を戻すと起動でき、保留していた末尾の復旧がそこで行われる。
func TestTornLineIsRepairedAfterAuthIsFixed(t *testing.T) {
	journal, _, auth := savedFiles(t)
	dir := writeDir(t, map[string]string{"auth.json": "{", "journal.jsonl": journal + tornLine})
	if _, err := startAndStop(t, dir); err == nil {
		t.Fatal("破損した auth.json で起動した")
	}
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(auth), 0o600); err != nil {
		t.Fatal(err)
	}
	if stderr, err := startAndStop(t, dir); err != nil || strings.Contains(stderr, "初期パスワード") {
		t.Fatalf("err = %v, stderr = %s", err, stderr)
	}
	for name, want := range map[string]string{"journal.jsonl": journal, "auth.json": auth} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want {
			t.Errorf("%s = %q %v, want %q", name, b, err, want)
		}
	}
	wantUnlocked(t, dir)
	h := startAt(t, dir, t0+60_000)
	if d := h.p.find("D-01"); len(d.History) != 3 || *d.temperature() != 42 {
		t.Errorf("復元した状態 = %+v", d)
	}
	mustReceive(t, h.Monitor, ptr(50))
	after := h.dump()
	if got := h.restart(0).dump(); got != after {
		t.Errorf("復旧後の追記を復元できない\n got %s\nwant %s", got, after)
	}
}

// 初回の認証の作成は、末尾の復旧と同じ起動で行われ、表示したパスワードでログインできる。
func TestAuthIsInitializedOnStartup(t *testing.T) {
	journal, _, _ := savedFiles(t)
	for name, files := range map[string]map[string]string{
		"空の保存先":   {},
		"末尾が書きかけ": {"journal.jsonl": journal + tornLine},
	} {
		t.Run(name, func(t *testing.T) {
			dir := writeDir(t, files)
			stderr, err := startAndStop(t, dir)
			if err != nil {
				t.Fatal(err)
			}
			issued := regexp.MustCompile(`(admin|viewer): (\S+)`).FindAllStringSubmatch(stderr, -1)
			if len(issued) != 2 {
				t.Fatalf("初期パスワードの表示 = %q", stderr)
			}
			a := testAuth(t, dir, time.Now) // 作成済みの auth.json を読む
			for _, m := range issued {
				if _, err := a.Login(m[1], m[2], ""); err != nil {
					t.Errorf("%s: %v", m[1], err)
				}
			}
			if b, err := os.ReadFile(filepath.Join(dir, "journal.jsonl")); err != nil || string(b) != strings.TrimSuffix(files["journal.jsonl"], tornLine) {
				t.Errorf("journal.jsonl = %q %v", b, err)
			}
			wantUnlocked(t, dir)
			if stderr, err := startAndStop(t, dir); err != nil || strings.Contains(stderr, "初期パスワード") {
				t.Errorf("2回目の起動: %v %q", err, stderr)
			}
		})
	}
}

// 検証後の書き込みに失敗した場合も、表示していないパスワードの auth.json を残さず、ロックを解放する。
func TestStartupWriteFailure(t *testing.T) {
	journal, _, _ := savedFiles(t)
	for name, block := range map[string]func(dir string) error{
		"journal.jsonlに書き込めない": func(dir string) error { return os.Chmod(filepath.Join(dir, "journal.jsonl"), 0o400) },
		"auth.jsonを作れない":       func(dir string) error { return os.Mkdir(filepath.Join(dir, "auth.json.tmp"), 0o700) },
	} {
		t.Run(name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root は読み取り専用のファイルにも書き込める")
			}
			dir := writeDir(t, map[string]string{"journal.jsonl": journal})
			if err := block(dir); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(filepath.Join(dir, "journal.jsonl"), 0o600) })
			stderr, err := startAndStop(t, dir)
			if err == nil || strings.Contains(stderr, "初期パスワード") {
				t.Fatalf("err = %v, stderr = %q", err, stderr)
			}
			if _, err := os.Stat(filepath.Join(dir, "auth.json")); !os.IsNotExist(err) {
				t.Errorf("auth.json が残った: %v", err)
			}
			if b, err := os.ReadFile(filepath.Join(dir, "journal.jsonl")); err != nil || string(b) != journal {
				t.Errorf("journal.jsonl = %q %v", b, err)
			}
			wantUnlocked(t, dir)
		})
	}
}
