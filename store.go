package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const compactEvery = 5_000 // ジャーナルがこの件数に達したらスナップショットにまとめる

// Store は「スナップショット＋追記ジャーナル」で状態をローカルに保存する。
// 次のファイルを、保存先の v2 フォルダに置く。形式と以前の版からの移行は version.go にある。
//
//   - state.json    ある時点の全状態。一時ファイルに書いてから置き換える
//   - journal.jsonl それ以降の変更。1行が1操作
//   - auth.json     利用者とログイン中のセッション（auth.go）
//   - lock          二重起動を防ぐOSの排他ロック。内容はなく、終了後も残してよい
//   - .gitignore    上のファイルをGitの対象から外す設定
type Store struct {
	dir     string
	lock    *os.File
	root    *os.File // 保存先の直下にある、以前の版の lock（Windows 以外で、フォルダに変えた起動の間だけ）
	f       *os.File // journal.jsonl。Prepare までは開かない（nil）
	size    int64    // 正常に書き込めた末尾の位置
	torn    int      // 末尾にある書きかけの行のバイト数。Prepare で取り除く
	entries int
	limit   int
}

var errLocked = errors.New("ロックは使用中です")

// lockWait は使用中のロックを待つ時間。強制終了の直後は、OSによる解放が少し遅れることがある。
const lockWait = time.Second

// lockDir は保存先の排他ロックを取得する。データを読む前に呼び、使い終わるまで保持する。
func lockDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(lockWait); ; time.Sleep(50 * time.Millisecond) {
		err = tryLock(f)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, errLocked) || time.Now().After(deadline) {
			f.Close()
			if errors.Is(err, errLocked) {
				return nil, fmt.Errorf("保存先 %s は起動中の別のサーバーが使用しています。そのサーバーを終了するか、-data で別のフォルダを指定してください: %w", dir, err)
			}
			return nil, fmt.Errorf("保存先 %s をロックできません: %w", dir, err)
		}
	}
}

// gitExcludes は、保存先のファイルをGitの対象から外す設定。末尾の * は一時ファイルや手作業の控えを含めるため。
// 保存先に別のファイルがあっても影響しないよう、すべてを除外する「*」は使わない。
var gitExcludes = []string{"/state.json*", "/journal.jsonl*", "/auth.json*", "/lock", "/.gitignore"}

// excludeFromGit は、保存先がGitリポジトリの中でもデータが追加されないよう .gitignore を作る。
// すでにある場合は利用者のファイルとみなして変更しない。除外できない、または確認できない場合は、
// 監視は続けられるため、起動は止めずにログで知らせる。
func excludeFromGit(dir string) {
	path := filepath.Join(dir, ".gitignore")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.WriteString("# iot-device-monitor-demo が作成した、保存データの除外設定\n" + strings.Join(gitExcludes, "\n") + "\n")
		err = errors.Join(err, f.Close())
	} else if fi, e := os.Lstat(path); e == nil {
		if !fi.Mode().IsRegular() {
			err = errors.New("通常のファイルではないため、Gitが読み取りません")
		} else if b, e := os.ReadFile(path); e != nil {
			err = e
		} else if err = nil; !excludesData(string(b)) {
			err = errors.New("保存データを除外する行が足りないか、後の行で取り消されています")
		}
	}
	if err != nil {
		log.Printf("注意: %s では、保存データがGitの対象から除外されない可能性があります（%v）。"+
			"保存先をリポジトリの外に変えるか、次の行を行頭に空白を入れずに末尾へ加えてください: %s",
			path, err, strings.Join(gitExcludes[:len(gitExcludes)-1], " "))
	}
}

// excludesData は、.gitignore の内容が保存データを確実に除外するかどうかを返す。
// 行の読み方はGitに合わせる。取り除くのは、先頭のBOM、行末のCR1つ、行末の半角空白だけで、
// 行頭の空白やタブはパターンの一部になる。判断できない書き方は「除外しない」とみなす。
// 後の行の「!」は除外を取り消せるため、それより前の行は数えない。
func excludesData(text string) bool {
	found := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimPrefix(text, "\ufeff"), "\n") {
		line = strings.TrimRight(strings.TrimSuffix(line, "\r"), " ")
		if strings.HasPrefix(line, "!") {
			clear(found)
		}
		found[strings.TrimPrefix(line, "/")] = true
	}
	for _, p := range gitExcludes[:len(gitExcludes)-1] { // .gitignore 自身は、含まれなくても問題ない
		if !found["*"] && !found[p[1:]] {
			return false
		}
	}
	return true
}

// openData は保存先 root をロックし、監視データと利用者を読み込んで、書き込める状態にする。
// 一方の復旧や作成が、もう一方の破損による拒否より先に行われないよう、すべての検証に成功するまで、既存のファイルを変更しない。
// issued は、初回だけ発行するパスワード。
func openData(root string, clock func() time.Time) (s *Store, p *persisted, a *Auth, issued map[string]string, err error) {
	l, err := locate(root)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if s, p, err = openStore(l.dir); err != nil {
		return nil, nil, nil, nil, errors.Join(err, l.close())
	}
	if a, issued, err = openAuth(l.dir, clock); err == nil && issued == nil {
		err = checkAuthSeq(l.dir, p, &a.data)
	}
	if err == nil {
		err = l.block()
	}
	if err == nil {
		excludeFromGit(root)
		err = s.Prepare()
	}
	if err == nil && issued != nil {
		// 前の auth.json で使った番号と重ならないようにする
		a.data.Seq = p.AuthSeq
		a.enqueue(Audit{Action: ActAuthInit})
		// 最後に保存する。後の処理が失敗すると、パスワードを表示できないまま auth.json だけが残ってしまう。
		err = a.save()
	}
	if err != nil {
		return nil, nil, nil, nil, errors.Join(err, s.Close(), l.close())
	}
	l.warnLegacyWrites()
	warnLeftovers(l.dir, "保存", "state.json"+tempSuffix, "auth.json"+tempSuffix)
	s.root = l.lock
	return s, p, a, issued, nil
}

// openStore は、この版のデータがあるフォルダをロックして状態を復元する。保存データは読み取るだけで、変更しない。
// 書き込みを始める前に、ほかの保存データも検証してから Prepare を呼ぶ。
func openStore(dir string) (_ *Store, _ *persisted, err error) {
	s := &Store{dir: dir, limit: compactEvery}
	if s.lock, err = lockDir(dir); err != nil {
		return nil, nil, err
	}
	p, err := s.load(false)
	if err != nil {
		return nil, nil, errors.Join(err, s.lock.Close())
	}
	return s, p, nil
}

// load は state.json と journal.jsonl を検証し、状態を復元する。ファイルは変更しない。
// legacy なら以前の版の形式として読む。以前の版では、初回の起動時や集約の前には、ファイルがないことがある。
func (s *Store) load(legacy bool) (*persisted, error) {
	path := filepath.Join(s.dir, "state.json")
	p, err := loadSnapshot(path, legacy)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(s.journal())
	if errors.Is(err, fs.ErrNotExist) {
		if _, err = os.Stat(path); err == nil {
			// state.json より後に作られることはない。控えの一部だけを戻すと、最近の変更が黙って失われる。
			err = corrupt(s.journal(), errors.New("state.json があるのに journal.jsonl がありません。控えから戻す場合は、フォルダ全体をコピーしてください"))
		} else if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}
	line := 1
	if !legacy {
		rest, ok := bytes.CutPrefix(b, []byte(journalHeader))
		if !ok {
			return nil, corrupt(s.journal(), errors.New("先頭の行に形式の番号がありません。以前の版で書き込まれた可能性があります。健全な控えから、フォルダ全体を戻してください"))
		}
		b, line, s.size = rest, 2, int64(len(journalHeader))
	}
	return p, s.replay(p, b, line)
}

func (s *Store) journal() string { return filepath.Join(s.dir, "journal.jsonl") }

// Prepare は追記を始められるようにする。検証中に見つけた書きかけの行も、ここで取り除く。
func (s *Store) Prepare() (err error) {
	if s.f, err = os.OpenFile(s.journal(), os.O_RDWR, 0); err != nil {
		return err
	}
	excludeFromGit(s.dir)
	if s.torn > 0 {
		log.Printf("journal.jsonl の末尾にある書きかけの行（%dバイト）を取り除きます", s.torn)
	}
	return s.rewind()
}

// corrupt は保存データの破損を示すエラーを作る。
func corrupt(path string, err error) error {
	return fmt.Errorf("保存データが壊れているため起動を中止しました（%s: %w）。元のファイルは変更していません。"+
		"初期状態から始める場合は、保存先のフォルダを別の場所へ移してから起動してください", path, err)
}

func loadSnapshot(path string, legacy bool) (*persisted, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if legacy {
			return defaultState(), nil
		}
		return nil, corrupt(path, errors.New("state.json がありません。控えから戻す場合は、フォルダ全体をコピーしてください"))
	}
	if err != nil {
		return nil, err
	}
	p := &persisted{}
	if err := unwrap(path, b, legacy, p); err != nil {
		return nil, err
	}
	for _, d := range p.Devices {
		// 旧版は、初回受信待ちも missing として保存していた
		if d != nil && d.State == StateMissing && d.StateSince == 0 {
			d.State = StateWaiting
		}
	}
	if p.Notices == nil {
		p.Notices = []Notice{} // 通知の機能がない旧版のデータ
	}
	if p.Audits == nil {
		p.Audits = []Audit{} // 操作の記録がない旧版のデータ
	}
	if p.Reads == nil {
		p.Reads = map[string]int64{} // 通知の既読がない旧版のデータ
	}
	if err := p.validate(); err != nil {
		return nil, corrupt(path, err)
	}
	return p, nil
}

// replay は journal.jsonl の first 行目以降の内容 b を検証しながら p に反映する。ファイルは変更しない。
func (s *Store) replay(p *persisted, b []byte, first int) error {
	snapshotSeq, prev := p.Seq, int64(0)
	bad := func(line int, err error) error {
		return corrupt(fmt.Sprintf("%s の %d 行目", s.journal(), line), err)
	}
	for line := first; len(b) > 0; line++ {
		end := bytes.IndexByte(b, '\n')
		if end < 0 {
			s.torn = len(b) // 書き込み中の強制終了で途切れた行。操作は完了していないため、反映しない
			break
		}
		var e Entry
		if err := json.Unmarshal(b[:end], &e); err != nil {
			return bad(line, err)
		}
		if err := e.validate(); err != nil {
			return bad(line, err)
		}
		// 番号の重複や欠落は、複数のプロセスによる書き込みや行の消失を示す
		if (line > first && e.Seq != prev+1) || e.Seq > p.Seq+1 {
			return bad(line, fmt.Errorf("通し番号 %d が連続していません", e.Seq))
		}
		prev = e.Seq
		if e.Seq > p.Seq { // スナップショットに反映済みの行は読み飛ばす
			if err := p.apply(e); err != nil {
				return bad(line, err)
			}
			// 途中の矛盾は後の行で上書きされて見えなくなるため、1行ごとに確認する
			if d := p.find(e.DeviceID); d != nil {
				if err := d.validate(); err != nil {
					return bad(line, err)
				}
			}
		}
		s.size += int64(end) + 1
		s.entries++
		b = b[end+1:]
	}
	if err := p.validate(); err != nil {
		return corrupt(s.journal(), err)
	}
	if prev <= snapshotSeq {
		// 集約の直後、ジャーナルを空にする前に終了していた。すべて反映済みのため、Prepare で空にする。
		// 残したまま追記すると、末尾の行が停電で失われていた場合に番号が途切れてしまう。
		s.size, s.entries = int64(len(journalHeader)), 0
	}
	return nil
}

// rewind は正常に書き込めた位置まで戻し、書きかけのデータを取り除く。
func (s *Store) rewind() error {
	if err := s.f.Truncate(s.size); err != nil {
		return err
	}
	_, err := s.f.Seek(s.size, io.SeekStart)
	return err
}

// Append は変更を1行追記する。失敗した場合は書きかけの行を残さない。
func (s *Store) Append(e Entry) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	// 前回の失敗で位置がずれている可能性があるため、常に末尾を指定して書き込む。
	_, err = s.f.WriteAt(b, s.size)
	if err == nil && (len(e.Events) > 0 || e.Mode != "" || e.Notice != nil || e.Audit != nil || e.opensSession()) {
		err = s.f.Sync() // 状態遷移、設定変更、操作の記録、接続の開始は、電源断でも失われないようディスクまで書き込む
	}
	if err != nil {
		return errors.Join(err, s.rewind())
	}
	s.size += int64(len(b))
	s.entries++
	return nil
}

// Compact は必要な場合だけ、全状態をスナップショットに保存してジャーナルを空にする。
func (s *Store) Compact(p *persisted) error {
	if s.entries < s.limit {
		return nil
	}
	b, err := wrap(p)
	if err != nil {
		return err
	}
	if err := replaceFile(filepath.Join(s.dir, "state.json"), b); err != nil {
		return err
	}
	// ここで強制終了しても、反映済みの行は通し番号で読み飛ばされる。
	s.size = int64(len(journalHeader))
	s.entries = 0
	return s.rewind()
}

const tempSuffix = ".tmp" // 作りかけのファイルとフォルダの名前に付ける。後に「-（数字）」が続く

// replaceFile は一時ファイルに書き終えてから置き換える。途中で終了しても、元の内容か新しい内容のどちらかが残る。
// 一時ファイルは毎回、重ならない名前で新しく作り、すでにあるファイルには触れない。
func replaceFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+tempSuffix+"-*")
	if err != nil {
		return err
	}
	n, err := f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return errors.Join(err, discard(f.Name(), b[:n]))
	}
	return commit(f.Name(), path, b)
}

// commit は、b を書き終えた tmp で path を置き換える。
// tmp が別の内容に変わっていれば、ほかのプログラムのものなので、使わずに残して失敗する。
func commit(tmp, path string, b []byte) error {
	if !holds(tmp, b) {
		return fmt.Errorf("%s がほかのプログラムに変更されたか、読み取れないため、保存を中止しました", tmp)
	}
	if err := os.Rename(tmp, path); err != nil {
		return errors.Join(err, discard(tmp, b))
	}
	return nil
}

// discard は、失敗した保存の一時ファイル tmp を、書いた内容 b のままなら削除する。保存は繰り返し試みるため、残すと増え続ける。
func discard(tmp string, b []byte) error {
	if !holds(tmp, b) {
		return nil
	}
	return os.Remove(tmp)
}

func holds(path string, b []byte) bool {
	got, err := os.ReadFile(path)
	return err == nil && bytes.Equal(got, b)
}

// Close は書き込みを終えてから、最後にロックを解放する。
func (s *Store) Close() error {
	var errs []error
	if s.f != nil { // Prepare の前なら、書き込んだものはない
		errs = append(errs, s.f.Sync(), s.f.Close())
	}
	errs = append(errs, s.lock.Close())
	if s.root != nil {
		errs = append(errs, s.root.Close())
	}
	return errors.Join(errs...)
}
