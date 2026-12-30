package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// 以前の版（コミット 710bd31 まで）は利用者の失効を認識せず、auth.json を保存し直すときに失効の情報を消してしまう。
// 以前の版そのものは変更できないため、次の3つで、この版のデータに触れられないようにする。
//
//  1. この版のデータは、保存先の中の v2 フォルダに分ける。以前の版のデータはコピーして引き継ぎ、変更しない。
//  2. 保存先の lock をフォルダに変える。以前の版は、ロックを取得できず、何も読み書きせずに起動を中止する。
//  3. v2 の各ファイルに形式の番号を付ける。以前の版が v2 を直接指定されても、どのファイルも読めずに起動を中止する。
//     反対に、以前の版の形式のファイルが v2 に置かれた場合は、この版が起動を中止する。
const (
	dataFormat    = 2
	formatDir     = "v2"
	journalHeader = `{"format":2}` + "\n" // journal.jsonl の先頭の行。以前の版は、通し番号がないため拒否する
	sourceFile    = "state.json.source"   // コピー元のSHA-256。名前は、既存の .gitignore の対象に含めるため
)

var legacyFiles = []string{"state.json", "journal.jsonl", "auth.json"}

const lockNotice = `This data folder has been moved to the "v2" subfolder.
Older versions must not write here, so "lock" is a folder instead of a file.
See "以前の版との併用" in README.md before removing it.
`

// wrap は state.json と auth.json の内容を作る。
// 以前の版が必要とする devices や users が最上位にないため、以前の版は破損とみなして拒否する。
func wrap(v any) ([]byte, error) {
	return json.Marshal(struct {
		Format int `json:"format"`
		Data   any `json:"data"`
	}{dataFormat, v})
}

// unwrap は wrap で作った内容を読む。legacy なら、以前の版の形式として読む。
func unwrap(path string, b []byte, legacy bool, v any) error {
	var e struct {
		Format *int            `json:"format"`
		Data   json.RawMessage `json:"data"`
	}
	err := json.Unmarshal(b, &e)
	switch {
	case err != nil:
	case legacy && e.Format != nil:
		return fmt.Errorf("%s は、保存先の中にある %s フォルダのデータです。-data には、その1つ上のフォルダを指定してください。元のファイルは変更していません", path, formatDir)
	case legacy:
		err = json.Unmarshal(b, v)
	case e.Format == nil:
		err = errors.New("以前の版の形式です。以前の版で書き込まれた可能性があり、利用者の失効が失われているおそれがあるため使用できません。健全な控えから、フォルダ全体を戻してください")
	case *e.Format != dataFormat:
		err = fmt.Errorf("データの形式（%d）に対応していません", *e.Format)
	default:
		err = json.Unmarshal(e.Data, v)
	}
	if err != nil {
		return corrupt(path, err)
	}
	return nil
}

// location は、利用者が指定した保存先 root と、この版のデータがある dir。
type location struct {
	root, dir string
	lock      *os.File // root の lock。以前の版と同時に動かないよう、フォルダに変えるまで保持する
	blocked   bool     // root の lock が、すでにフォルダになっている
}

// locate はこの版のデータの場所を返す。まだなければ、以前の版のデータをコピーするか、初期状態で作る。
func locate(root string) (_ *location, err error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	l := &location{root: root, dir: filepath.Join(root, formatDir)}
	lock := filepath.Join(root, "lock")
	fi, err := os.Lstat(lock)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case fi.IsDir():
		l.blocked = true
	case !emptyFile(fi):
		return nil, notOurs(lock)
	}
	if !l.blocked {
		if l.lock, err = lockDir(root); err != nil {
			return nil, err
		}
	}
	// 同時に起動したこの版が作り終えている場合があるため、ロックを取得した後に確認する
	if fi, err = os.Lstat(l.dir); errors.Is(err, fs.ErrNotExist) {
		if l.blocked {
			// 以前の版のデータからもう一度コピーすると、移行後の失効や権限の変更が黙って失われる
			err = corrupt(l.dir, errors.New("移行済みの保存先に v2 フォルダがありません。控えから戻す場合は、フォルダ全体をコピーしてください"))
		} else {
			err = l.create()
		}
	} else if err == nil && fi.Mode().IsRegular() {
		err = notOurs(l.dir) // 名前の変更で置き換えると、利用者のファイルが消える
	}
	if err != nil {
		return nil, errors.Join(err, l.close())
	}
	return l, nil
}

// notOurs は、このアプリが作ったと確認できないもの（値はそのパス）を、消したり置き換えたりせずに起動を中止するためのエラー。
type notOurs string

func (p notOurs) Error() string {
	return fmt.Sprintf("%s は、このアプリが作ったものと確認できないため起動を中止しました。変更はしていません。必要なファイルなら別の場所へ移すか、-data で別のフォルダを指定してください", string(p))
}

// emptyFile は、このアプリの lock とみなせるかどうかを返す。どの版も、lock には何も書き込まない。
func emptyFile(fi fs.FileInfo) bool { return fi.Mode().IsRegular() && fi.Size() == 0 }

// create は、以前の版のデータを検証してから v2 フォルダを作る。途中で終了しても不完全な v2 が残らないよう、
// 重ならない名前で作り終えてから名前を変える。以前の版のファイルは読み取るだけで、変更しない。
func (l *location) create() error {
	sums, err := legacySums(l.root)
	if err != nil {
		return err
	}
	p, err := (&Store{dir: l.root}).load(true)
	if err != nil {
		return err
	}
	d, err := readAuth(filepath.Join(l.root, "auth.json"), true)
	if err != nil {
		return err
	}
	if d != nil {
		if err := checkAuthSeq(l.root, p, d); err != nil {
			return err
		}
	}
	warnLeftovers(l.root, "移行", formatDir+tempSuffix)
	tmp, err := os.MkdirTemp(l.root, formatDir+tempSuffix+"-*") // 必ず新しく作り、すでにあるものには触れない
	if err != nil {
		return err
	}
	if err = writeData(tmp, p, d, sums); err == nil {
		err = checkCreated(tmp, d != nil)
	}
	if err == nil {
		err = retry(lockWait, func() error {
			err := renameNew(tmp, l.dir)
			if _, e := os.Lstat(l.dir); err != nil && e == nil {
				return notOurs(l.dir) // 移行中に、ほかのプログラムが作った
			}
			return err
		})
	}
	if err != nil {
		// 片付けると、その間にほかのプログラムが加えたり置き換えたりしたファイルも消すおそれがあるため、何も削除しない
		return errors.Join(err, fmt.Errorf("作りかけの %s を残しました。%s", tmp, leftoverNotice))
	}
	if len(sums) > 0 {
		log.Printf("以前の版の保存データを %s へコピーしました。元のファイルは変更していません", l.dir)
	}
	return nil
}

const leftoverNotice = "利用者とログインの情報を含むことがあるため、ほかの人が読める場所に置かないでください。中身を確認し、不要なら削除してください"

// warnLeftovers は、dir にある prefixes で始まる名前のものを、前回の work の途中で残った可能性があるとして知らせる。
// 利用者のものと区別できないため、削除も再利用もしない。
func warnLeftovers(dir, work string, prefixes ...string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return // 知らせるだけなので、起動は続ける
	}
	for _, e := range entries {
		if slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(e.Name(), p) }) {
			log.Printf("注意: %s があります。前回の%sが途中で終わったときに残った可能性がありますが、確認できないため、使わずにそのまま残します。%s", filepath.Join(dir, e.Name()), work, leftoverNotice)
		}
	}
}

// writeData は dir に、この版の形式ですべてのファイルを書き込む。d が nil なら auth.json は作らない。
// 同じ名前のファイルがすでにあれば、置き換えずに失敗する。
func writeData(dir string, p *persisted, d *authData, sums map[string]string) error {
	excludeFromGit(dir)
	state, err := wrap(p)
	if err != nil {
		return err
	}
	source, err := json.Marshal(sums)
	if err != nil {
		return err
	}
	files := map[string][]byte{"state.json": state, "journal.jsonl": []byte(journalHeader), sourceFile: source}
	if d != nil {
		if files["auth.json"], err = wrap(d); err != nil {
			return err
		}
	}
	for name, b := range files {
		if err := createFile(filepath.Join(dir, name), b); err != nil {
			return err
		}
	}
	return nil
}

// checkCreated は、dir に writeData が作ったもの以外があれば失敗する。
// そのまま v2 にすると、名前によっては、使い始めた後の保存で置き換えてしまうため。
func checkCreated(dir string, auth bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch name := e.Name(); {
		case name == "state.json", name == "journal.jsonl", name == sourceFile, name == ".gitignore":
		case name == "auth.json" && auth:
		default:
			return notOurs(filepath.Join(dir, name))
		}
	}
	return nil
}

// createFile は path を新しく作る。すでにあれば、置き換えずに失敗する。
func createFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return notOurs(path)
	}
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Sync(), f.Close())
}

// block は root の lock をフォルダに変え、以前の版が起動できないようにする。
// その間に以前の版が割り込んで lock を使い始めた場合は、使用中の lock を消さずに失敗し、この版は起動しない。
func (l *location) block() error {
	if l.blocked {
		return nil
	}
	path := filepath.Join(l.root, "lock")
	aside, err := os.MkdirTemp(l.dir, "lock.tmp-*")
	if err != nil {
		return err
	}
	moved := filepath.Join(aside, "lock")
	defer os.Remove(aside) // 中に何か残っていれば、削除されない
	move := os.Rename      // Unixでは、renameNew が使うリンクに対応しないディスクがあるため
	if runtime.GOOS == "windows" {
		move = renameNew
	}
	// 確認してから削除すると、その間に作られたファイルを消すおそれがあるため、ほかから見えない場所へ移してから確認する
	swap := func() error {
		if err := move(path, moved); err == nil {
			fi, err := os.Lstat(moved)
			if err != nil {
				return err
			}
			if !emptyFile(fi) {
				if err := renameNew(moved, path); err != nil {
					return errors.Join(notOurs(path), fmt.Errorf("%s へ移したまま、元に戻せません: %w", moved, err))
				}
				return notOurs(path)
			}
			if err := retry(lockWait, func() error { return os.Remove(moved) }); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return os.Mkdir(path, 0o700)
	}
	if runtime.GOOS == "windows" {
		// 開いたファイルは削除できないため、先に閉じる。以前の版が使い始めた lock も、同じ理由で削除に失敗する。
		// 同時に起動したこの版は、v2 のロックを待つ間だけ lock を開いているので、あきらめるまで待つ。
		err = l.lock.Close()
		l.lock = nil
		if err == nil {
			err = retry(3*lockWait, swap)
		}
	} else {
		// 使用中でも削除できるため、繰り返さない。削除前の lock を開いて待っている以前の版が動き出さないよう、
		// ロックは終了まで保持する。
		err = swap()
	}
	if errors.As(err, new(notOurs)) {
		return err
	}
	if err != nil {
		return fmt.Errorf("以前の版が使用中か、lock をフォルダに変えられません: %w", err)
	}
	l.blocked = true
	return createFile(filepath.Join(path, "README.txt"), []byte(lockNotice))
}

func (l *location) close() error {
	if l.lock == nil {
		return nil
	}
	return l.lock.Close()
}

// retry は、ウイルス対策ソフトなどがファイルを一時的に開いている場合に備えて、少しの間だけ繰り返す。
// 待っても変わらない notOurs では、すぐにやめる。
func retry(wait time.Duration, f func() error) error {
	for deadline := time.Now().Add(wait); ; time.Sleep(50 * time.Millisecond) {
		if err := f(); err == nil || errors.As(err, new(notOurs)) || time.Now().After(deadline) {
			return err
		}
	}
}

// legacySums は、root にある以前の版のファイルのSHA-256を返す。
func legacySums(root string) (map[string]string, error) {
	sums := map[string]string{}
	for _, name := range legacyFiles {
		b, err := os.ReadFile(filepath.Join(root, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		h := sha256.Sum256(b)
		sums[name] = hex.EncodeToString(h[:])
	}
	return sums, nil
}

// warnLegacyWrites は、移行後に以前の版のファイルが変わっていれば知らせる。
// この版のデータは v2 に分かれていて影響を受けないため、起動は止めず、変更の取り込みもしない。
func (l *location) warnLegacyWrites() {
	var before map[string]string
	b, err := os.ReadFile(filepath.Join(l.dir, sourceFile))
	if err == nil {
		err = json.Unmarshal(b, &before)
	}
	now, err2 := legacySums(l.root)
	if err := errors.Join(err, err2); err != nil {
		log.Printf("注意: 以前の版で書き込まれたかどうかを確認できません: %v", err)
		return
	}
	var changed []string
	for _, name := range legacyFiles {
		if sum, ok := now[name]; ok && sum != before[name] { // 片付けて、なくなっている場合は問題ない
			changed = append(changed, name)
		}
	}
	if len(changed) > 0 {
		log.Printf("注意: %s にある以前の版のファイル（%s）が、移行後に変わっています。以前の版で起動した可能性があります。"+
			"その間の記録と利用者の変更は取り込まず、%s のデータで続けます。確認が済んだら、これらのファイルを別のフォルダへ移してください",
			l.root, strings.Join(changed, "、"), l.dir)
	}
}

// checkAuthSeq は、auth.json と操作の記録が同じ時点のものかを確認する。
// auth.json だけが古い場合や以前の版が保存し直した場合は、失効や権限の変更が失われているため、使用しない。
func checkAuthSeq(dir string, p *persisted, d *authData) error {
	next := d.Seq + 1 // まだ記録に移していない最初の番号
	if len(d.Pending) > 0 {
		next = d.Pending[0].Seq
	}
	switch {
	case d.Seq < p.AuthSeq:
		return corrupt(filepath.Join(dir, "auth.json"), fmt.Errorf("操作の記録（%d）より古い内容（%d）です。失効や権限の変更が失われているおそれがあります。控えから戻す場合は、フォルダ全体をコピーしてください", p.AuthSeq, d.Seq))
	case next > p.AuthSeq+1:
		return corrupt(filepath.Join(dir, "state.json"), fmt.Errorf("操作の記録（%d）が auth.json（%d）より古く、記録が欠けています。控えから戻す場合は、フォルダ全体をコピーしてください", p.AuthSeq, d.Seq))
	}
	return nil
}
