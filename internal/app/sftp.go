// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// handleSftpCwd GET /api/sftp/cwd?session=<id>
// 返回该 SSH 会话的初始当前目录（登录 shell 启动目录，通常即 home）。
// 通过执行一次 pwd 获取；失败时回退 "/"。
// 说明：交互式终端内 cd 后无法自动跟踪，仅用于会话建立时的初始定位。
func (a *App) handleSftpCwd(w http.ResponseWriter, r *http.Request) {
	sess, err := a.mgr.Get(r.URL.Query().Get("session"))
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	out, _, _, err := sess.Exec("pwd")
	cwd := "/"
	if err == nil {
		if t := strings.TrimSpace(out); strings.HasPrefix(t, "/") {
			cwd = t
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"cwd": cwd})
}

// handleSftpList GET /api/sftp/ls?session=<id>&path=<dir>
func (a *App) handleSftpList(w http.ResponseWriter, r *http.Request) {
	sess, err := a.mgr.Get(r.URL.Query().Get("session"))
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	dir := r.URL.Query().Get("path")
	infos, err := sess.List(dir)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	type entry struct {
		Name    string    `json:"name"`
		Size    int64     `json:"size"`
		IsDir   bool      `json:"is_dir"`
		Mode    string    `json:"mode"`
		ModTime time.Time `json:"mod_time"`
		UID     uint32    `json:"uid"`
		GID     uint32    `json:"gid"`
		Owner   string    `json:"owner"` // 所属用户（解析失败为空）
		Group   string    `json:"group"` // 所属用户组（解析失败为空）
	}
	entries := make([]entry, 0, len(infos))
	for _, fi := range infos {
		oi := sess.Owner(fi)
		entries = append(entries, entry{
			Name:    fi.Name(),
			Size:    fi.Size(),
			IsDir:   fi.IsDir(),
			Mode:    fi.Mode().String(),
			ModTime: fi.ModTime(),
			UID:     oi.UID,
			GID:     oi.GID,
			Owner:   oi.User,
			Group:   oi.Group,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": dir, "entries": entries})
}

// handleSftpDownload GET /api/sftp/download?session=<id>&path=<file>
func (a *App) handleSftpDownload(w http.ResponseWriter, r *http.Request) {
	sess, err := a.mgr.Get(r.URL.Query().Get("session"))
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		httpError(w, http.StatusBadRequest, "path 不能为空")
		return
	}
	f, err := sess.Open(p)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		httpError(w, http.StatusBadRequest, "目标不是可下载的文件")
		return
	}
	name := path.Base(p)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition",
		mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	_, _ = io.Copy(w, f)
	a.audit("download", p, name, "ok", r.URL.Query().Get("session"))
}

// handleSftpUpload POST /api/sftp/upload (multipart: file, session, path)
// path 为目标目录（或以 / 结尾表示目录），远程文件名取上传文件原名。
func (a *App) handleSftpUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		httpError(w, http.StatusBadRequest, "multipart 解析失败: "+err.Error())
		return
	}
	sess, err := a.mgr.Get(r.FormValue("session"))
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	dir := r.FormValue("path")
	if dir == "" {
		dir = "."
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		httpError(w, http.StatusBadRequest, "缺少上传文件字段 file")
		return
	}
	defer file.Close()

	target := path.Join(dir, header.Filename)
	remote, err := sess.Create(target)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer remote.Close()
	n, err := io.Copy(remote, file)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "写入远程文件失败: "+err.Error())
		return
	}
	a.audit("upload", target, header.Filename, "ok", r.FormValue("session"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": target, "size": n})
}

// handleSftpMkdir POST /api/sftp/mkdir {session, path}
func (a *App) handleSftpMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session string `json:"session"`
		Path    string `json:"path"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, err := a.mgr.Get(req.Session)
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	if err := sess.Mkdir(req.Path); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.audit("mkdir", req.Path, "", "ok", req.Session)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleSftpDelete POST /api/sftp/delete {session, path?, paths?[...], is_dir?}
// 支持批量删除：传 paths 数组一次删除多项；仅传 path 时按单条（兼容旧前端）。
// 目录递归删除；返回 deleted/failed 与逐项错误。
func (a *App) handleSftpDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session string   `json:"session"`
		Path    string   `json:"path"`
		Paths   []string `json:"paths"`
		IsDir   bool     `json:"is_dir"` // 仅单 path 模式生效（批量时按 Stat 判定）
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	sess, err := a.mgr.Get(req.Session)
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	paths := req.Paths
	if len(paths) == 0 && req.Path != "" {
		paths = []string{req.Path}
	}
	if len(paths) == 0 {
		httpError(w, http.StatusBadRequest, "path/paths 不能为空")
		return
	}
	deleted, failed := 0, 0
	var errs []string
	for _, p := range paths {
		fi, se := sess.Stat(p)
		isDir := req.IsDir
		if se == nil {
			isDir = fi.IsDir()
		}
		var de error
		if isDir {
			de = sess.RemoveDir(p)
		} else {
			de = sess.Remove(p)
		}
		if de != nil {
			failed++
			errs = append(errs, p+": "+de.Error())
			continue
		}
		deleted++
		a.audit("delete", p, boolToType(isDir), "ok", req.Session)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      failed == 0,
		"deleted": deleted,
		"failed":  failed,
		"errors":  errs,
	})
}

// handleSftpExists GET /api/sftp/exists?session=<id>&path=<p> → {exists, is_dir}
// 供前端在复制/拖拽前判断目标是否已有同名项（决定是否提示覆盖）。
func (a *App) handleSftpExists(w http.ResponseWriter, r *http.Request) {
	sess, err := a.mgr.Get(r.URL.Query().Get("session"))
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	p := r.URL.Query().Get("path")
	fi, se := sess.Stat(p)
	exists := se == nil
	writeJSON(w, http.StatusOK, map[string]any{"exists": exists, "is_dir": exists && fi.IsDir()})
}

// handleSftpStat GET /api/sftp/stat?session=<id>&path=<p>
// 返回单个远端对象的属性（类型/大小/权限位/修改时间），供「属性」对话框展示与改权限。
func (a *App) handleSftpStat(w http.ResponseWriter, r *http.Request) {
	sess, err := a.mgr.Get(r.URL.Query().Get("session"))
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		httpError(w, http.StatusBadRequest, "path 不能为空")
		return
	}
	fi, err := sess.Stat(p)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	mode := fi.Mode()
	oi := sess.Owner(fi)
	writeJSON(w, http.StatusOK, map[string]any{
		"name":     path.Base(p),
		"path":     p,
		"is_dir":   fi.IsDir(),
		"size":     fi.Size(),
		"mode":     mode.String(),
		"perm":     uint32(mode.Perm()), // 低 9 位权限位（rwxrwxrwx）
		"mod_time": fi.ModTime(),
		"uid":      oi.UID,
		"gid":      oi.GID,
		"owner":    oi.User,
		"group":    oi.Group,
	})
}

// handleSftpRename POST /api/sftp/rename {session, path, new_name}
// 在同一目录内重命名（new_name 仅为新名，不含路径分隔符）。
func (a *App) handleSftpRename(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session string `json:"session"`
		Path    string `json:"path"`
		NewName string `json:"new_name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Path == "" || req.NewName == "" {
		httpError(w, http.StatusBadRequest, "path/new_name 不能为空")
		return
	}
	if strings.ContainsAny(req.NewName, "/\\") {
		httpError(w, http.StatusBadRequest, "新名称不能包含路径分隔符")
		return
	}
	sess, err := a.mgr.Get(req.Session)
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	newPath := path.Join(path.Dir(req.Path), req.NewName)
	if err := sess.Rename(req.Path, newPath); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.audit("rename", req.Path+" → "+newPath, "", "ok", req.Session)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": newPath})
}

// handleSftpChmod POST /api/sftp/chmod {session, path, perm}
// perm 为低 9 位权限位（rwx rwx rwx 组成八进制，如 0o644/0o755）。
func (a *App) handleSftpChmod(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session string `json:"session"`
		Path    string `json:"path"`
		Perm    uint32 `json:"perm"`
	}
	if err := decodeJSON(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Path == "" {
		httpError(w, http.StatusBadRequest, "path 不能为空")
		return
	}
	sess, err := a.mgr.Get(req.Session)
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	perm := os.FileMode(req.Perm & 0o777)
	if err := sess.Chmod(req.Path, perm); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.audit("chmod", req.Path, "perm="+strconv.FormatUint(uint64(perm), 8), "ok", req.Session)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// textReadLimit 文本打开单次读取上限：2 MiB（超过部分截断并标记 truncated）。
const textReadLimit = 2 << 20

// handleSftpReadText GET /api/sftp/read-text?session=<id>&path=<file>
// 「文本打开」：把远端文件作为文本快速读出（不落盘），供前端模态框直接查看。
//   - 仅支持普通文件；目录返回 400；
//   - 前 8 KiB 含 NUL 判为二进制文件，返回 415（提示改用下载）；
//   - 最多读取 2 MiB，超出截断并返回 truncated=true（前端提示「仅显示前 2 MiB」）；
//   - 内容按 UTF-8 原样返回，valid_utf8=false 表示含非 UTF-8 字节（如 GBK），前端提示可能乱码。
func (a *App) handleSftpReadText(w http.ResponseWriter, r *http.Request) {
	sess, err := a.mgr.Get(r.URL.Query().Get("session"))
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		httpError(w, http.StatusBadRequest, "path 不能为空")
		return
	}
	f, err := sess.Open(p)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if fi.IsDir() {
		httpError(w, http.StatusBadRequest, "目标是目录，请先进入目录")
		return
	}
	limit := fi.Size()
	truncated := false
	if limit > textReadLimit {
		limit = textReadLimit
		truncated = true
	}
	buf := make([]byte, limit)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		httpError(w, http.StatusInternalServerError, "读取远程文件失败: "+err.Error())
		return
	}
	buf = buf[:n]
	// 二进制探测：前 8 KiB 出现 NUL 字节 → 判为二进制（可执行/压缩包/图片等），拒绝文本打开。
	sniff := buf
	if len(sniff) > 8192 {
		sniff = sniff[:8192]
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		httpError(w, http.StatusUnsupportedMediaType, "该文件是二进制文件，无法按文本打开，请使用「下载」")
		return
	}
	a.audit("read-text", p, path.Base(p), "ok", r.URL.Query().Get("session"))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"path":       p,
		"name":       path.Base(p),
		"size":       fi.Size(),
		"truncated":  truncated,
		"valid_utf8": utf8.Valid(buf),
		"content":    string(buf),
	})
}

// handleLocalDrives GET /api/local/drives
// 枚举本地盘符：Windows 返回盘符列表（"C:\"…），非 Windows 返回 "/"。
// 同时回传 platform/sep，前端据此决定「上级到顶」的呈现（Windows 盘符列表 / POSIX 原地不动）。
func (a *App) handleLocalDrives(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"drives":   localDrives(),
		"platform": runtime.GOOS,
		"sep":      string(filepath.Separator),
	})
}

// boolToType 把 is_dir 转为审计 detail 描述。
func boolToType(isDir bool) string {
	if isDir {
		return "目录"
	}
	return "文件"
}

// decodeJSON 解码请求体。
func decodeJSON(r *http.Request, v any) error {
	err := json.NewDecoder(r.Body).Decode(v)
	if err != nil {
		return errors.New("请求体解析失败: " + err.Error())
	}
	return nil
}
