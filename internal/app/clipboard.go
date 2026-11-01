// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"archive/zip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"open123go/internal/sshx"
)

// clipItem 剪贴板中的一条条目。
// Session 非空表示来自某远程会话；为空表示来自操作员本机（local）。
// IsDir 标识是否目录（粘贴时需递归处理）。
type clipItem struct {
	Session string `json:"session"` // 远程会话 ID；空表示本地
	Path    string `json:"path"`    // 远程用 "/" 分隔，本地用 OS 分隔
	IsDir   bool   `json:"is_dir"`
}

// Clipboard 进程内剪贴板（支持多选、复制/剪切）。
type Clipboard struct {
	mu    sync.Mutex
	cut   bool
	items []clipItem
}

// NewClipboard 创建空剪贴板。
func NewClipboard() *Clipboard { return &Clipboard{} }

// Set 替换剪贴板内容。
func (c *Clipboard) Set(items []clipItem, cut bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = items
	c.cut = cut
}

// Get 读取剪贴板内容。
func (c *Clipboard) Get() (items []clipItem, cut bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]clipItem(nil), c.items...), c.cut
}

// handleClipboardSet POST /api/clipboard/set {items:[{session,path,is_dir}], cut:bool}
func (a *App) handleClipboardSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Items []clipItem `json:"items"`
		Cut   bool       `json:"cut"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Items) == 0 {
		httpError(w, http.StatusBadRequest, "items 不能为空")
		return
	}
	a.clip.Set(req.Items, req.Cut)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(req.Items), "cut": req.Cut})
}

// handleClipboardGet GET /api/clipboard → 返回当前剪贴板内容
func (a *App) handleClipboardGet(w http.ResponseWriter, r *http.Request) {
	items, cut := a.clip.Get()
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "cut": cut})
}

// handleClipboardPaste POST /api/clipboard/paste {session, dest}
// 将剪贴板中的条目粘贴到目标远程会话 dest 目录：
//   - 远程条目：同会话为普通拷贝，跨会话由服务端中转流式拷贝（remote→remote）；
//   - 本地条目（session 为空）：上传到远端（local→remote），与「上传到远端」同一套
//     落位与权限语义（localCopyMode：Windows 源权限位不可信则保持目标默认）。
//
// cut=true 时拷贝完成后删除源（移动）。
func (a *App) handleClipboardPaste(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session   string `json:"session"` // 目标远程会话 ID
		Dest      string `json:"dest"`    // 目标目录（远程路径）
		Overwrite bool   `json:"overwrite"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	dst, err := a.mgr.Get(req.Session)
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	items, cut := a.clip.Get()
	if len(items) == 0 {
		httpError(w, http.StatusBadRequest, "剪贴板为空")
		return
	}
	destDir := req.Dest
	if destDir == "" {
		destDir = "."
	}
	var copied, failed, skipped int
	var lastErr string
	for _, it := range items {
		if it.Session == "" {
			// 本地条目 → 上传到远端
			if e := localToRemoteCopy(dst, it.Path, destDir); e != nil {
				failed++
				lastErr = e.Error()
				continue
			}
			if cut {
				_ = os.RemoveAll(it.Path)
			}
			copied++
			continue
		}
		src, e := a.mgr.Get(it.Session)
		if e != nil {
			failed++
			lastErr = e.Error()
			continue
		}
		// 顶层项在目标已存在且非覆盖时整项跳过
		topTarget := filepath.ToSlash(path.Join(destDir, filepath.Base(it.Path)))
		if _, se := dst.Stat(topTarget); se == nil && !req.Overwrite {
			skipped++
			continue
		}
		if e := remoteToRemoteCopy(src, dst, it.Path, destDir); e != nil {
			failed++
			lastErr = e.Error()
			continue
		}
		if cut {
			if it.IsDir {
				_ = src.RemoveDir(it.Path)
			} else {
				_ = src.Remove(it.Path)
			}
		}
		copied++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      failed == 0 && skipped == 0,
		"copied":  copied,
		"failed":  failed,
		"skipped": skipped,
		"error":   lastErr,
	})
}

// handleClipboardPasteLocal POST /api/clipboard/paste-local {dest}
// 将剪贴板中的条目落到操作员本机 dest 目录：
//   - 远程条目：下载到本机（remote→local）；
//   - 本地条目（session 为空）：本机内复制（local→local），权限按 localCopyMode
//     语义套用，目录权限深→浅恢复。
//
// cut=true 时落位完成后删除源。
func (a *App) handleClipboardPasteLocal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Dest      string `json:"dest"` // 本机目标目录
		Overwrite bool   `json:"overwrite"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Dest == "" {
		req.Dest = "."
	}
	items, cut := a.clip.Get()
	if len(items) == 0 {
		httpError(w, http.StatusBadRequest, "剪贴板为空")
		return
	}
	if e := os.MkdirAll(req.Dest, 0o755); e != nil {
		httpError(w, http.StatusInternalServerError, "创建本地目标目录失败: "+e.Error())
		return
	}
	var copied, failed, skipped int
	var lastErr string
	for _, it := range items {
		if it.Session == "" {
			// 本地→本地：程序内复制/剪切本机文件或目录
			if e := localToLocalCopy(it.Path, req.Dest); e != nil {
				failed++
				lastErr = e.Error()
				continue
			}
			if cut {
				_ = os.RemoveAll(it.Path)
			}
			copied++
			continue
		}
		src, e := a.mgr.Get(it.Session)
		if e != nil {
			failed++
			lastErr = e.Error()
			continue
		}
		// 顶层项在本机目标已存在且非覆盖时，判断是否整项跳过。
		// 仅当本机已是「完整副本」（文件大小与远端一致且 >0，或目录非空）才跳过；
		// 否则视为上次传输中断遗留的残缺文件（典型为 0 字节），清理后重写，
		// 避免「复制成功但字节数为 0」的假象。
		topTarget := filepath.Join(req.Dest, filepath.Base(it.Path))
		if !req.Overwrite {
			if localTargetComplete(src, it.Path, topTarget) {
				skipped++
				continue
			}
			// 清理上次的残缺残留（0 字节 / 大小不符 / 空目录），remoteToLocalCopy 内 os.Create 会截断重写
			if _, se := os.Stat(topTarget); se == nil {
				_ = os.RemoveAll(topTarget)
			}
		}
		if e := remoteToLocalCopy(src, it.Path, req.Dest); e != nil {
			failed++
			lastErr = e.Error()
			continue
		}
		if cut {
			if it.IsDir {
				_ = src.RemoveDir(it.Path)
			} else {
				_ = src.Remove(it.Path)
			}
		}
		copied++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      failed == 0 && skipped == 0,
		"copied":  copied,
		"failed":  failed,
		"skipped": skipped,
		"error":   lastErr,
	})
}

// ---- 远程递归拷贝辅助（均保留源权限，语义见 perm.go） ----

// remoteToRemoteCopy 将 src 会话的 srcPath（文件或目录）拷贝到 dst 会话的 dstDir 下。
// 目录以**同名顶层目录**落在 dstDir 下（与上传/下载一致，也与调用方
// 「目标是否已存在 dstDir/<名字>」的跳过判断一致）；内容写完后按深→浅恢复目录权限。
func remoteToRemoteCopy(src, dst *sshx.Session, srcPath, dstDir string) error {
	fi, err := src.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("源路径不可访问: %w", err)
	}
	name := remoteBaseName(srcPath)
	dstRoot := filepath.ToSlash(path.Join(filepath.ToSlash(dstDir), name))
	if !fi.IsDir() {
		if err := streamRemoteFile(src, srcPath, dst, dstRoot); err != nil {
			return err
		}
		if m, ok := remoteCopyMode(fi); ok {
			applyRemotePerm(dst, dstRoot, m, "远端拷贝")
		}
		return nil
	}
	if err := mkdirRemote(dst, dstRoot); err != nil {
		return err
	}
	// 目录权限先收集、最后统一倒序恢复：源目录可能是 0500/0555，
	// 先收紧会导致随后写入失败（见 perm.go 约束 1）。
	var dirs []permItem
	if m, ok := remoteCopyMode(fi); ok {
		dirs = append(dirs, permItem{Path: dstRoot, Mode: m})
	}
	if err := copyRemoteTree(src, dst, srcPath, dstRoot, &dirs); err != nil {
		return err
	}
	applyDirPerms(dirs, func(p string, m os.FileMode) { applyRemotePerm(dst, p, m, "远端拷贝") }, "远端拷贝")
	return nil
}

// copyRemoteTree 递归拷贝远端目录内容（srcDir → dstDir）：
// 文件边写边恢复权限，目录只收集权限、由调用方在全部内容写完后统一倒序恢复。
func copyRemoteTree(src, dst *sshx.Session, srcDir, dstDir string, dirs *[]permItem) error {
	infos, err := src.List(srcDir)
	if err != nil {
		return err
	}
	for _, info := range infos {
		name := info.Name()
		if name == "." || name == ".." {
			continue
		}
		sp := path.Join(srcDir, name)
		dp := path.Join(dstDir, name)
		if info.IsDir() {
			if err := mkdirRemote(dst, dp); err != nil {
				return err
			}
			if m, ok := remoteCopyMode(info); ok {
				*dirs = append(*dirs, permItem{Path: dp, Mode: m})
			}
			if err := copyRemoteTree(src, dst, sp, dp, dirs); err != nil {
				return err
			}
			continue
		}
		if err := streamRemoteFile(src, sp, dst, dp); err != nil {
			return err
		}
		if m, ok := remoteCopyMode(info); ok {
			applyRemotePerm(dst, dp, m, "远端拷贝")
		}
	}
	return nil
}

// mkdirRemote 创建远端目录；已存在且确为目录时视为成功（覆盖式拷贝需与既有目录合并，
// 与 cp -r 语义一致），否则返回错误。
func mkdirRemote(sess *sshx.Session, p string) error {
	if fi, err := sess.Stat(p); err == nil {
		if fi.IsDir() {
			return nil
		}
		return fmt.Errorf("%s 已存在且不是目录", p)
	}
	return sess.Mkdir(p)
}

// remoteToLocalCopy 将 src 会话的 srcPath（文件或目录）下载到本机 localDir 下。
// 目录以同名顶层目录落位，内容写完后按深→浅恢复目录权限；
// 权限按 chmodLocal 的平台语义套用（Windows 仅映射只读位）。
func remoteToLocalCopy(src *sshx.Session, srcPath, localDir string) error {
	fi, err := src.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("源路径不可访问: %w", err)
	}
	name := remoteBaseName(srcPath)
	localRoot := filepath.Join(localDir, filepath.FromSlash(name))
	if !fi.IsDir() {
		if err := streamRemoteFileToLocal(src, srcPath, localRoot); err != nil {
			return err
		}
		if m, ok := remoteCopyMode(fi); ok {
			applyLocalPerm(localRoot, m, "下载到本机")
		}
		return nil
	}
	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		return err
	}
	var dirs []permItem
	if m, ok := remoteCopyMode(fi); ok {
		dirs = append(dirs, permItem{Path: localRoot, Mode: m})
	}
	if err := copyRemoteTreeToLocal(src, srcPath, localRoot, &dirs); err != nil {
		return err
	}
	applyDirPerms(dirs, func(p string, m os.FileMode) { applyLocalPerm(p, m, "下载到本机") }, "下载到本机")
	return nil
}

// copyRemoteTreeToLocal 递归把远端目录内容下载到本机（srcDir → dstDir）；
// 文件边写边恢复权限，目录权限由调用方最后统一倒序恢复。
func copyRemoteTreeToLocal(src *sshx.Session, srcDir, dstDir string, dirs *[]permItem) error {
	infos, err := src.List(srcDir)
	if err != nil {
		return err
	}
	for _, info := range infos {
		name := info.Name()
		if name == "." || name == ".." {
			continue
		}
		sp := path.Join(srcDir, name)
		dp := filepath.Join(dstDir, filepath.FromSlash(name))
		if info.IsDir() {
			if err := os.MkdirAll(dp, 0o755); err != nil {
				return err
			}
			if m, ok := remoteCopyMode(info); ok {
				*dirs = append(*dirs, permItem{Path: dp, Mode: m})
			}
			if err := copyRemoteTreeToLocal(src, sp, dp, dirs); err != nil {
				return err
			}
			continue
		}
		if err := streamRemoteFileToLocal(src, sp, dp); err != nil {
			return err
		}
		if m, ok := remoteCopyMode(info); ok {
			applyLocalPerm(dp, m, "下载到本机")
		}
	}
	return nil
}

// remoteBaseName 取远端路径的基名（远端路径恒用 "/"，末尾有 "/" 时按目录处理）。
func remoteBaseName(p string) string {
	return path.Base(strings.TrimSuffix(filepath.ToSlash(p), "/"))
}

// streamRemoteFile 在两个远程会话间流式拷贝单个文件。
func streamRemoteFile(src *sshx.Session, srcPath string, dst *sshx.Session, dstPath string) error {
	rf, err := src.Open(srcPath)
	if err != nil {
		return err
	}
	defer rf.Close()
	wf, err := dst.Create(dstPath)
	if err != nil {
		return err
	}
	defer wf.Close()
	_, err = io.Copy(wf, rf)
	return err
}

// streamRemoteFileToLocal 将单个远程文件流式下载到本机。
func streamRemoteFileToLocal(src *sshx.Session, srcPath, localPath string) error {
	rf, err := src.Open(srcPath)
	if err != nil {
		return err
	}
	defer rf.Close()
	wf, err := os.Create(localPath)
	if err != nil {
		return err
	}
	defer wf.Close()
	_, err = io.Copy(wf, rf)
	return err
}

// ---- 程序内剪贴板：本地条目通路（local→remote / local→local） ----

// localToRemoteCopy 将本机 srcPath（文件或目录）上传到远端 dstDir 下（程序内剪贴板粘贴到远端）。
// 目录以同名顶层目录落位，复用上传链路的 collectLocalFiles 收集逻辑（含空目录与权限），
// 权限语义与「上传到远端」一致（localCopyMode：Windows 源权限位不可信则保持目标默认）；
// 目录权限在内容全部写完后按深→浅恢复（见 perm.go 约束 1）。
func localToRemoteCopy(sess *sshx.Session, srcPath, dstDir string) error {
	items, dirs, isDir, err := collectLocalFiles(srcPath)
	if err != nil {
		return fmt.Errorf("读取本地路径失败: %w", err)
	}
	top := filepath.Base(srcPath)
	prefix := filepath.ToSlash(dstDir)
	if isDir {
		prefix = path.Join(prefix, top)
		if err := mkdirAllRemote(sess, prefix); err != nil {
			return err
		}
	}
	var dirPerms []permItem
	if isDir {
		for _, d := range dirs {
			dp := path.Join(prefix, d.Rel)
			if err := mkdirAllRemote(sess, dp); err != nil {
				return err
			}
			if d.Mode != 0 {
				dirPerms = append(dirPerms, permItem{Path: dp, Mode: d.Mode})
			}
		}
	}
	for _, it := range items {
		target := path.Join(prefix, it.Rel)
		if err := mkdirAllRemote(sess, path.Dir(target)); err != nil {
			return err
		}
		if err := streamLocalFileToRemote(it.Src, sess, target); err != nil {
			return err
		}
		if it.Mode != 0 {
			applyRemotePerm(sess, target, it.Mode, "剪贴板上传")
		}
	}
	applyDirPerms(dirPerms, func(p string, m os.FileMode) { applyRemotePerm(sess, p, m, "剪贴板上传") }, "剪贴板上传")
	return nil
}

// streamLocalFileToRemote 将单个本机文件写入远端 dstPath（覆盖式，语义同粘贴链路的其余通路）。
func streamLocalFileToRemote(localPath string, dst *sshx.Session, dstPath string) error {
	lf, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer lf.Close()
	wf, err := dst.Create(dstPath)
	if err != nil {
		return err
	}
	defer wf.Close()
	_, err = io.Copy(wf, lf)
	return err
}

// localToLocalCopy 将本机 srcPath（文件或目录）复制到本机 dstDir 下（程序内剪贴板 本地→本地）。
// 权限按 localCopyMode 语义（Windows 源位不可信则保持默认），目录权限深→浅恢复。
// 目标落点等于源或落在源目录内部时拒绝（否则会无限递归）。
func localToLocalCopy(srcPath, dstDir string) error {
	fi, err := os.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("源路径不可访问: %w", err)
	}
	dstRoot := filepath.Join(dstDir, filepath.Base(srcPath))
	if absSrc, e1 := filepath.Abs(srcPath); e1 == nil {
		if absDst, e2 := filepath.Abs(dstRoot); e2 == nil {
			if rel, re := filepath.Rel(absSrc, absDst); re == nil && (rel == "." || !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..") {
				return fmt.Errorf("不能把目录复制到其自身内部")
			}
		}
	}
	if !fi.IsDir() {
		if err := copyLocalFile(srcPath, dstRoot); err != nil {
			return err
		}
		if m, ok := localCopyMode(fi); ok {
			applyLocalPerm(dstRoot, m, "本地拷贝")
		}
		return nil
	}
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	var dirs []permItem
	if m, ok := localCopyMode(fi); ok {
		dirs = append(dirs, permItem{Path: dstRoot, Mode: m})
	}
	if err := copyLocalTreeToLocal(srcPath, dstRoot, &dirs); err != nil {
		return err
	}
	applyDirPerms(dirs, func(p string, m os.FileMode) { applyLocalPerm(p, m, "本地拷贝") }, "本地拷贝")
	return nil
}

// copyLocalTreeToLocal 递归复制本机目录内容（srcDir → dstDir）；
// 文件边写边恢复权限，目录权限由调用方最后统一倒序恢复。
func copyLocalTreeToLocal(srcDir, dstDir string, dirs *[]permItem) error {
	ents, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		sp := filepath.Join(srcDir, e.Name())
		dp := filepath.Join(dstDir, e.Name())
		info, ierr := e.Info()
		if ierr != nil {
			return ierr
		}
		if info.IsDir() {
			if err := os.MkdirAll(dp, 0o755); err != nil {
				return err
			}
			if m, ok := localCopyMode(info); ok {
				*dirs = append(*dirs, permItem{Path: dp, Mode: m})
			}
			if err := copyLocalTreeToLocal(sp, dp, dirs); err != nil {
				return err
			}
			continue
		}
		if err := copyLocalFile(sp, dp); err != nil {
			return err
		}
		if m, ok := localCopyMode(info); ok {
			applyLocalPerm(dp, m, "本地拷贝")
		}
	}
	return nil
}

// copyLocalFile 复制单个本机文件（覆盖式）。
func copyLocalFile(srcPath, dstPath string) error {
	sf, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer sf.Close()
	df, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	defer df.Close()
	_, err = io.Copy(df, sf)
	return err
}

// ---- 本地文件系统 ----

// localEntry 本地目录条目。
type localEntry struct {
	Name string `json:"name"`
	// Path 条目绝对路径：由后端按本机分隔符拼接（Linux/macOS 用 "/"，Windows 用 "\"），
	// 前端一律直接使用，不再自行拼接路径，避免跨平台分隔符错误。
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	IsDir   bool   `json:"is_dir"`
	ModTime int64  `json:"mod_time"` // Unix 毫秒，便于前端无时区歧义
}

// localParent 返回 dir 的上级目录，以及是否已到达文件系统根。
// 到达根时 parent 为空串（POSIX "/" 与 Windows 盘根 "C:\" 均视为根）。
// 是否展示「盘符列表」由前端按 platform 决定，后端不掺入平台 UI 语义。
func localParent(dir string) (string, bool) {
	clean := filepath.Clean(dir)
	up := filepath.Dir(clean)
	if up == clean {
		return "", true
	}
	return up, false
}

// handleLocalExists GET /api/local/exists?path=<p> → {exists, is_dir}
// 供前端判断本机目标是否已有同名项（决定是否提示覆盖）。
func (a *App) handleLocalExists(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	fi, se := os.Stat(p)
	exists := se == nil
	writeJSON(w, http.StatusOK, map[string]any{"exists": exists, "is_dir": exists && fi.IsDir()})
}

// handleLocalList GET /api/local/ls?path=<dir> → 列出本机目录
// path 为空时按「上次使用的本机目录（仍可用）→ 用户主目录」定位，返回的 path 恒为
// 绝对路径（前端以此为基准导航）。响应同时给出 sep/platform/parent/is_root 与每个条目的
// 绝对 path，使前端无需自行拼接路径，跨平台（Windows "\"、Linux/macOS "/"）行为一致。
func (a *App) handleLocalList(w http.ResponseWriter, r *http.Request) {
	dir := r.URL.Query().Get("path")
	if dir == "" {
		// 未指定路径：优先「上次使用的本机目录」（记录仍可用时）。这条兜底让
		// 「启动即回到上次目录」在服务端也成立——前端脚本失效或旧版页面同样受益。
		if saved := a.savedLocalDir(); saved != "" {
			dir = saved
		} else if home, e := os.UserHomeDir(); e == nil {
			dir = home
		} else {
			dir = "."
		}
	}
	if abs, e := filepath.Abs(dir); e == nil {
		dir = abs
	}
	// Windows 下裸盘符（"C:"）归一为 "C:\"，否则 filepath.Clean 会把它当相对路径处理
	if v := filepath.VolumeName(dir); v != "" && dir == v {
		dir += string(filepath.Separator)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "读取本地目录失败: "+err.Error())
		return
	}
	out := make([]localEntry, 0, len(entries))
	for _, e := range entries {
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		out = append(out, localEntry{
			Name:    e.Name(),
			Path:    filepath.Join(dir, e.Name()),
			Size:    info.Size(),
			IsDir:   info.IsDir(),
			ModTime: info.ModTime().UnixMilli(),
		})
	}
	parent, isRoot := localParent(dir)
	writeJSON(w, http.StatusOK, map[string]any{
		"path":     dir,
		"sep":      string(filepath.Separator),
		"platform": runtime.GOOS,
		"parent":   parent,
		"is_root":  isRoot,
		"entries":  out,
	})
}

// handleLocalDownload GET /api/local/download?path=<file|dir>
// 文件 → 直接流式下载；目录 → 实时打包为 zip 流式下载。
func (a *App) handleLocalDownload(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" {
		httpError(w, http.StatusBadRequest, "path 不能为空")
		return
	}
	fi, err := os.Stat(p)
	if err != nil {
		httpError(w, http.StatusNotFound, "本地路径不存在: "+err.Error())
		return
	}
	if !fi.IsDir() {
		f, err := os.Open(p)
		if err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer f.Close()
		name := filepath.Base(p)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition",
			fmt.Sprintf("attachment; filename=\"%s\"", name))
		w.Header().Set("Content-Length", fmt.Sprint(fi.Size()))
		_, _ = io.Copy(w, f)
		return
	}

	// 目录：zip 流式打包
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename=\"%s.zip\"", filepath.Base(p)))
	zw := zip.NewWriter(w)
	defer zw.Close()
	base := filepath.Clean(p)
	err = filepath.Walk(p, func(fp string, info os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		if info.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(base, fp)
		if rerr != nil {
			rel = info.Name()
		}
		// 用 CreateHeader 显式写入条目权限与修改时间：解压端（unzip/7z）据此还原
		// 权限位，可执行脚本、0700 目录不会在「打包下载」这一环丢掉权限。
		hdr := &zip.FileHeader{Name: filepath.ToSlash(rel), Method: zip.Deflate}
		hdr.SetMode(info.Mode())
		hdr.Modified = info.ModTime()
		zf, zerr := zw.CreateHeader(hdr)
		if zerr != nil {
			return zerr
		}
		src, oerr := os.Open(fp)
		if oerr != nil {
			return oerr
		}
		defer src.Close()
		_, err := io.Copy(zf, src)
		return err
	})
	if err != nil {
		// 头已写入，无法再改状态码；记录日志由中间件覆盖
		fmt.Fprintf(os.Stderr, "[local] zip 打包失败: %v\n", err)
	}
}

// handleLocalDelete POST /api/local/delete  {paths:[<本地绝对路径>]}
// 删除本机文件或目录（os.RemoveAll 递归），供 SFTP 本地侧删除使用。
// 返回 {ok, deleted, failed, errors}；任意一项失败不影响其余项。
func (a *App) handleLocalDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Paths) == 0 {
		httpError(w, http.StatusBadRequest, "paths 不能为空")
		return
	}
	deleted, failed := 0, 0
	var errs []string
	for _, p := range req.Paths {
		if p == "" {
			failed++
			errs = append(errs, "空路径")
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			failed++
			errs = append(errs, p+": "+err.Error())
			continue
		}
		deleted++
		a.audit("local-delete", p, "文件/目录", result2str(true), "")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      failed == 0,
		"deleted": deleted,
		"failed":  failed,
		"errors":  errs,
	})
}
