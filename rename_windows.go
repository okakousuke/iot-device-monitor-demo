package main

import (
	"os"
	"syscall"
)

// renameNew は from の名前を to に変える。to がすでにあれば、何であっても置き換えずに失敗する。
// 確認と変更をOSがまとめて行うため、直前に別のプロセスが to を作った場合も消さない。
// os.Rename は、Windowsでは移動先を置き換える指定で呼び出すため、使わない。
func renameNew(from, to string) error {
	f, err := syscall.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	t, err := syscall.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	if err := syscall.MoveFile(f, t); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}
