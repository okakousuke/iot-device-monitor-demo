//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package main

import "os"

// renameNew は from の名前を to に変える。to にファイルか、空でないフォルダがあれば、置き換えずに失敗する。
// 確認と変更をOSがまとめて行うため、直前に別のプロセスが to を作った場合も消さない。
func renameNew(from, to string) error {
	fi, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return os.Rename(from, to) // フォルダでファイルを置き換えることは、OSが拒否する
	}
	// ファイルの名前の変更は移動先を置き換えるため、同じ名前があれば失敗するリンクを使う
	if err := os.Link(from, to); err != nil {
		return err
	}
	return os.Remove(from)
}
