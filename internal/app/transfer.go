// open123go 社区版 —— 纯 Go 跨平台运维助手
// Copyright (c) 2026 一二三生活科技(北京)有限公司. All rights reserved.
// Author: fanmateds@163.com
// SPDX-License-Identifier: GPL-3.0-or-later OR LicenseRef-Commercial

package app

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"open123go/internal/sshx"
)

// 本文件实现「本地文件栏 ⇄ 远端 SFTP」的双向拖拽传输：
//   上传：POST /api/sftp/upload-local    {session, src(本地绝对路径), dest_dir(远端目录)}
//   下载：POST /api/sftp/download-local  {session, remote_path(远端路径), local_dir(本地目录)}
// 支持文件与目录（目录递归）。响应为 NDJSON 流：逐文件结果行 + 字节级进度行，最后一行 done 汇总。
//
// 任务栏相关能力：
//   - 断点续传（resume=true）：按目标端已有文件大小作为偏移量，从中断处继续写（上传写远端 / 下载写本地）。
//   - 中止：客户端 abort 后 r.Context() 取消，拷贝循环检测到即停止并保留已写入的部分文件，
//     使「续传」能在下次请求中真正接着传。
//   - 进度：字节级进度行（每 ~150ms 或每个文件结束时输出），前端据此绘制进度条。

// xferLine 单个文件的最终结果行。
type xferLine struct {
	File    string `json:"file"`
	Index   int    `json:"index"`
	Total   int    `json:"total"`
	OK      bool   `json:"ok"`
	Skipped bool   `json:"skipped,omitempty"`
	Resumed bool   `json:"resumed,omitempty"` // 目标端已完整存在且大小一致，本次跳过不重传
	Error   string `json:"error,omitempty"`
}

// xferProg 字节级进度行（prog=true 用于与 xferLine 区分）。
type xferProg struct {
	Prog      bool   `json:"prog"`
	File      string `json:"file"`       // 当前文件相对路径
	Bytes     int64  `json:"bytes"`      // 当前文件已传字节
	FileSize  int64  `json:"file_size"`  // 当前文件总字节
	Done      int64  `json:"done"`       // 全部文件已传字节（含当前文件已传部分）
	TotalSize int64  `json:"total_size"` // 全部文件总字节
}

// xferDone 传输结束汇总行。
type xferDone struct {
	Done    bool `json:"done"`
	Copied  int  `json:"copied"`
	Failed  int  `json:"failed"`
	Skipped int  `json:"skipped"` // 因目标已存在且 overwrite=false 而跳过的顶层项数
	Aborted bool `json:"aborted,omitempty"`
}

// xferItem 待传输文件：本地路径 / 远端路径 / 相对路径（POSIX 风格，用于目标拼接与进度展示）。
type xferItem struct {
	Rel  string // 相对路径（正斜杠）
	Src  string // 源端完整路径
	Dst  string // 目标端完整路径
	Size int64  // 文件大小（用于进度总量估算；未知为 -1）
	Mode os.FileMode
}

// xferDir 待建立的目录：相对路径（源根自身为 ""，其余为正斜杠相对路径）+ 源端权限。
// Mode 为 0 表示权限未知或不可信（Windows 本地源），此时不套用、保留目标端默认权限。
type xferDir struct {
	Rel  string
	Mode os.FileMode
}

// writeXferLine 输出一行 NDJSON 并立即 flush。
func writeXferLine(w io.Writer, v any) {
	b, _ := json.Marshal(v)
	_, _ = w.Write(append(b, '\n'))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// xferProgress 负责汇总与节流输出字节级进度，并向上提供取消检查。
type xferProgress struct {
	w          io.Writer
	ctx        context.Context
	totalBytes int64
	doneBytes  int64 // 此前已完成文件的字节合计
	lastEmit   time.Time
}

func newXferProgress(ctx context.Context, w io.Writer, total int64) *xferProgress {
	return &xferProgress{w: w, ctx: ctx, totalBytes: total}
}

// aborted 返回是否已被客户端取消。
func (p *xferProgress) aborted() bool {
	select {
	case <-p.ctx.Done():
		return true
	default:
		return false
	}
}

// emit 输出一行进度（节流：默认 150ms 一条，force=true 时强制输出）。
func (p *xferProgress) emit(file string, fileBytes, fileSize int64, force bool) {
	if p == nil {
		return
	}
	if !force && time.Since(p.lastEmit) < 150*time.Millisecond {
		return
	}
	p.lastEmit = time.Now()
	writeXferLine(p.w, xferProg{
		Prog: true, File: file, Bytes: fileBytes, FileSize: fileSize,
		Done: p.doneBytes + fileBytes, TotalSize: p.totalBytes,
	})
}

// finishFile 累加已完成文件的字节数（用于全局进度）。
func (p *xferProgress) finishFile(n int64) {
	if p == nil {
		return
	}
	p.doneBytes += n
}

// copyStream 分块拷贝，逐块检查取消信号并通过 onChunk 上报进度。
// 返回 ctx.Err() 表示被取消；其余为读写错误。
func copyStream(ctx context.Context, dst io.Writer, src io.Reader, onChunk func(int64)) error {
	buf := make([]byte, 256<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
			if onChunk != nil {
				onChunk(int64(n))
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// mkdirAllRemote 递归创建远端目录，已存在则跳过。
// 保持入参路径形态：绝对路径（/开头）逐级用 / 拼接；相对路径不带前导 /，
// 避免 pkg/sftp 服务端把相对路径误解析到文件系统根。
func mkdirAllRemote(sess *sshx.Session, dir string) error {
	if dir == "" || dir == "." || dir == "/" {
		return nil
	}
	parts := strings.Split(strings.Trim(dir, "/"), "/")
	cur := ""
	if strings.HasPrefix(dir, "/") {
		cur = "/"
	}
	for i, p := range parts {
		if p == "" {
			continue
		}
		if i == 0 {
			cur += p // "/"→"/rmt"；相对→"rmt"
		} else {
			cur += "/" + p
		}
		if _, err := sess.Stat(cur); err == nil {
			continue
		}
		if err := sess.Mkdir(cur); err != nil {
			// 并发/权限等场景下 Mkdir 失败但目录实际存在时不算错误
			if _, e2 := sess.Stat(cur); e2 != nil {
				return err
			}
		}
	}
	return nil
}

// collectLocalFiles 递归收集本地待上传文件列表（目录→展开；文件→单条）。
// 额外返回目录列表 dirs（含空目录，首项为源根自身 Rel=""），用于目标端建立完整目录树；
// 每个文件与目录都带上源端权限，供上传完成后逐项恢复（见 perm.go）。
func collectLocalFiles(src string) ([]xferItem, []xferDir, bool, error) {
	info, err := os.Stat(src)
	if err != nil {
		return nil, nil, false, err
	}
	if !info.IsDir() {
		it := xferItem{Rel: filepath.ToSlash(filepath.Base(src)), Src: src, Size: info.Size()}
		if m, ok := localCopyMode(info); ok {
			it.Mode = m
		}
		return []xferItem{it}, nil, false, nil
	}
	var items []xferItem
	var dirs []xferDir
	root := xferDir{}
	if m, ok := localCopyMode(info); ok {
		root.Mode = m
	}
	dirs = append(dirs, root)
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		relSlash := filepath.ToSlash(rel)
		fi, ierr := d.Info()
		if d.IsDir() {
			if relSlash != "." {
				fd := xferDir{Rel: relSlash}
				if ierr == nil {
					if m, ok := localCopyMode(fi); ok {
						fd.Mode = m
					}
				}
				dirs = append(dirs, fd)
			}
			return nil
		}
		var size int64 = -1
		if ierr == nil {
			size = fi.Size()
		}
		it := xferItem{Rel: relSlash, Src: p, Size: size}
		if ierr == nil {
			if m, ok := localCopyMode(fi); ok {
				it.Mode = m
			}
		}
		items = append(items, it)
		return nil
	})
	if err != nil {
		return nil, nil, true, err
	}
	return items, dirs, true, nil
}

// collectRemoteFiles 递归收集远端待下载文件列表（目录→展开；文件→单条）。
// 额外返回目录列表 dirs（含空目录，首项为源根自身 Rel=""），用于本机端建立完整目录树；
// 每个文件与目录都带上远端权限，供下载完成后逐项恢复（见 perm.go）。
func collectRemoteFiles(sess *sshx.Session, rp string) ([]xferItem, []xferDir, bool, error) {
	fi, err := sess.Stat(rp)
	if err != nil {
		return nil, nil, false, err
	}
	if !fi.IsDir() {
		it := xferItem{Rel: path.Base(strings.TrimSuffix(rp, "/")), Src: rp, Size: fi.Size()}
		if m, ok := remoteCopyMode(fi); ok {
			it.Mode = m
		}
		return []xferItem{it}, nil, false, nil
	}
	var items []xferItem
	var dirs []xferDir
	root := xferDir{}
	if m, ok := remoteCopyMode(fi); ok {
		root.Mode = m
	}
	dirs = append(dirs, root)
	var walk func(dir, relBase string) error
	walk = func(dir, relBase string) error {
		infos, err := sess.List(dir)
		if err != nil {
			return err
		}
		for _, inf := range infos {
			name := inf.Name()
			if name == "." || name == ".." {
				continue
			}
			full := path.Join(dir, name)
			rel := name
			if relBase != "" {
				rel = relBase + "/" + name
			}
			if inf.IsDir() {
				fd := xferDir{Rel: rel}
				if m, ok := remoteCopyMode(inf); ok {
					fd.Mode = m
				}
				dirs = append(dirs, fd)
				if err := walk(full, rel); err != nil {
					return err
				}
			} else {
				it := xferItem{Rel: rel, Src: full, Size: inf.Size()}
				if m, ok := remoteCopyMode(inf); ok {
					it.Mode = m
				}
				items = append(items, it)
			}
		}
		return nil
	}
	if err := walk(rp, ""); err != nil {
		return nil, nil, true, err
	}
	return items, dirs, true, nil
}

// uploadTotalLocalBytes 预扫描本地源，估算上传总字节数（用于进度条分母）。
func uploadTotalLocalBytes(src string) int64 {
	items, _, _, err := collectLocalFiles(src)
	if err != nil {
		return 0
	}
	return totalItemBytes(items)
}

// totalItemBytes 估算待传总量（未知大小的按 0 计），用于进度条分母。
func totalItemBytes(items []xferItem) int64 {
	var n int64
	for _, it := range items {
		if it.Size > 0 {
			n += it.Size
		}
	}
	return n
}

// uploadOneLocalToRemote 把本机单个文件/目录 src 上传到远端 destDir，
// 写入 NDJSON 逐文件结果，并通过 prog 上报字节进度（不含 done 汇总与审计），
// 返回 (copied, failed, skipped)。prog 由调用方创建，便于多源共用一条总体进度。
// 目录会递归并自动在目标下建立同名顶层目录与完整目录树（含空目录）。
// resume=true 时按目标端已有文件大小断点续传；ctx 取消时立即停止。
func (a *App) uploadOneLocalToRemote(ctx context.Context, sess *sshx.Session, src, destDir string, overwrite, resume bool, prog *xferProgress, w io.Writer) (copied, failed, skipped int) {
	items, dirs, isDir, err := collectLocalFiles(src)
	if err != nil {
		writeXferLine(w, xferLine{File: filepath.Base(src), Index: 1, Total: 1, Error: "读取本地路径失败: " + err.Error()})
		return 0, 1, 0
	}
	// 顶层项（源本身）在目标已存在且非覆盖时，整项跳过。
	// 目录上传时顶层名 = 源目录名；文件上传时顶层名 = 文件名。
	top := filepath.Base(src)
	topTarget := path.Join(destDir, top)
	if _, se := sess.Stat(topTarget); se == nil && !overwrite && !resume {
		writeXferLine(w, xferLine{File: top, Index: 1, Total: len(items), Skipped: true})
		return 0, 0, 1
	}
	// 确保目标目录存在（文件直传 / 目录上传的父目录）
	if err := mkdirAllRemote(sess, destDir); err != nil {
		writeXferLine(w, xferLine{File: destDir, Index: 1, Total: len(items), Error: err.Error()})
		return 0, 1, 0
	}
	// 目录上传：先在目标下建立完整目录树（顶层同名目录 + 各子目录，含空目录）。
	// 各目录的源权限只收集、不在此时套用——源目录可能是 0500/0555，先收紧会挡住
	// 后续写入；等内容全部传完后由 applyDirPerms 按深→浅倒序恢复（见 perm.go 约束 1）。
	var dirPerms []permItem
	if isDir {
		for _, d := range dirs {
			dp := path.Join(destDir, top)
			label := top
			if d.Rel != "" {
				dp = path.Join(destDir, top, d.Rel)
				label = d.Rel
			}
			if err := mkdirAllRemote(sess, dp); err != nil {
				writeXferLine(w, xferLine{File: label, Index: 0, Total: len(items), Error: err.Error()})
				continue
			}
			if d.Mode != 0 {
				dirPerms = append(dirPerms, permItem{Path: dp, Mode: d.Mode})
			}
		}
	}
	for i, it := range items {
		if prog.aborted() {
			return copied, failed, skipped
		}
		// 目录上传：内容落在 destDir/top/ 之下，保留源目录名；文件上传：直接落在 destDir。
		prefix := destDir
		if isDir {
			prefix = path.Join(destDir, top)
		}
		target := path.Join(prefix, it.Rel)
		// 上级目录（含目录上传的子目录层级）逐一确保存在
		if err := mkdirAllRemote(sess, path.Dir(target)); err != nil {
			failed++
			writeXferLine(w, xferLine{File: it.Rel, Index: i + 1, Total: len(items), Error: err.Error()})
			continue
		}
		n, doneAlready, e := uploadOneFile(ctx, sess, it.Src, target, it.Size, resume, prog, it.Rel)
		switch {
		case e != nil:
			if ctx.Err() != nil { // 被中止：不算失败，保留现场供续传
				// 目录权限也不恢复：保留可写权限，续传才能继续往里写
				return copied, failed, skipped
			}
			failed++
			writeXferLine(w, xferLine{File: it.Rel, Index: i + 1, Total: len(items), Error: e.Error()})
		case doneAlready:
			copied++
			writeXferLine(w, xferLine{File: it.Rel, Index: i + 1, Total: len(items), OK: true, Resumed: true})
		default:
			copied++
			writeXferLine(w, xferLine{File: it.Rel, Index: i + 1, Total: len(items), OK: true})
		}
		// 写入端已关闭，此时按源权限恢复（断点续传「已完整」的项同样对齐权限）
		if e == nil && it.Mode != 0 {
			applyRemotePerm(sess, target, it.Mode, "上传")
		}
		prog.finishFile(n)
	}
	applyDirPerms(dirPerms, func(p string, m os.FileMode) { applyRemotePerm(sess, p, m, "上传") }, "上传")
	return copied, failed, skipped
}

// uploadOneFile 上传单个本地文件到远端 target，支持断点续传。
// 返回 (本次实际写入字节数, 目标已完整存在而跳过, error)。
func uploadOneFile(ctx context.Context, sess *sshx.Session, srcPath, target string, srcSize int64, resume bool, prog *xferProgress, rel string) (int64, bool, error) {
	lf, err := os.Open(srcPath)
	if err != nil {
		return 0, false, err
	}
	defer lf.Close()
	if lfi, serr := lf.Stat(); serr == nil {
		srcSize = lfi.Size()
	}

	offset := int64(0)
	if resume {
		if rfi, rerr := sess.Stat(target); rerr == nil && !rfi.IsDir() {
			rs := rfi.Size()
			if rs == srcSize { // 已传完整
				return 0, true, nil
			}
			if rs > 0 && rs < srcSize {
				offset = rs // 从断点继续
			}
		}
	}
	if offset > 0 {
		// 断点续传：不截断远端文件，定位到断点后追加写入
		if _, err := lf.Seek(offset, io.SeekStart); err != nil {
			return 0, false, err
		}
		rf, err := sess.OpenFile(target, os.O_WRONLY|os.O_CREATE)
		if err != nil {
			return 0, false, err
		}
		defer rf.Close()
		if _, err := rf.Seek(offset, io.SeekStart); err != nil {
			return 0, false, err
		}
		n, cerr := copyToRemote(ctx, rf, lf, offset, srcSize, prog, rel)
		return n, false, cerr
	}
	// 全新传输（或远端更大需重置）：Create 会截断，避免残留旧内容
	rf, err := sess.Create(target)
	if err != nil {
		return 0, false, err
	}
	defer rf.Close()
	n, cerr := copyToRemote(ctx, rf, lf, 0, srcSize, prog, rel)
	return n, false, cerr
}

// copyToRemote 从本地文件流拷贝到远端写入端，并上报字节进度。
func copyToRemote(ctx context.Context, dst io.Writer, src io.Reader, offset, size int64, prog *xferProgress, rel string) (int64, error) {
	sent := int64(0)
	prog.emit(rel, offset, size, true) // 续传时起始进度即为已有偏移量
	err := copyStream(ctx, dst, src, func(n int64) {
		sent += n
		prog.emit(rel, offset+sent, size, false)
	})
	if err != nil {
		return sent, err
	}
	prog.emit(rel, offset+sent, size, true)
	return sent, nil
}

// handleSftpUploadLocal POST /api/sftp/upload-local
// 把本机文件/目录（src）上传到远端目录 dest_dir，目录会递归并自动建远端目录。
func (a *App) handleSftpUploadLocal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session   string `json:"session"`
		Src       string `json:"src"`
		DestDir   string `json:"dest_dir"`
		Overwrite bool   `json:"overwrite"` // false 时目标已存在则跳过整个源
		Resume    bool   `json:"resume"`    // true 时按目标端已有大小断点续传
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
	if req.Src == "" {
		httpError(w, http.StatusBadRequest, "src 不能为空")
		return
	}
	destDir := req.DestDir
	if destDir == "" {
		destDir = "/"
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")

	prog := newXferProgress(r.Context(), w, uploadTotalLocalBytes(req.Src))
	copied, failed, skipped := a.uploadOneLocalToRemote(r.Context(), sess, req.Src, destDir, req.Overwrite, req.Resume, prog, w)
	aborted := r.Context().Err() != nil
	writeXferLine(w, xferDone{Done: true, Copied: copied, Failed: failed, Skipped: skipped, Aborted: aborted})
	if aborted {
		a.audit("upload", req.Src+" → "+destDir, "已中止", "abort", req.Session)
		return
	}
	fi, _ := os.Stat(req.Src)
	detail := "文件"
	if fi != nil && fi.IsDir() {
		detail = "目录"
	}
	a.audit("upload", req.Src+" → "+destDir, detail, result2str(failed == 0 && skipped == 0), req.Session)
}

// handleSftpDownloadLocal POST /api/sftp/download-local
// 把远端文件/目录（remote_path）下载到本机目录 local_dir，目录递归并自动建本地目录。
func (a *App) handleSftpDownloadLocal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session    string `json:"session"`
		RemotePath string `json:"remote_path"`
		LocalDir   string `json:"local_dir"`
		Overwrite  bool   `json:"overwrite"` // false 时目标已存在则跳过整个源
		Resume     bool   `json:"resume"`    // true 时按本机已有大小断点续传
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
	if req.RemotePath == "" {
		httpError(w, http.StatusBadRequest, "remote_path 不能为空")
		return
	}
	localDir := req.LocalDir
	if localDir == "" {
		httpError(w, http.StatusBadRequest, "local_dir 不能为空")
		return
	}
	items, dirs, isDir, err := collectRemoteFiles(sess, req.RemotePath)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "读取远端路径失败: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")

	ctx := r.Context()
	copied, failed, skipped := 0, 0, 0
	// 顶层项（源本身）在目标已存在且非覆盖时，判断是否整项跳过。
	// 仅当本机已是「完整副本」（文件大小与远端一致且 >0，或目录非空）才跳过；
	// 否则视为上次传输中断遗留的残缺文件（典型为 0 字节），清理后由后续下载重写，
	// 避免「复制成功但字节数为 0」的假象。
	top := path.Base(strings.TrimSuffix(req.RemotePath, "/"))
	topTarget := filepath.Join(localDir, top)
	if !req.Overwrite && !req.Resume {
		if localTargetComplete(sess, req.RemotePath, topTarget) {
			skipped = 1
			writeXferLine(w, xferLine{File: top, Index: 1, Total: len(items), Skipped: true})
			writeXferLine(w, xferDone{Done: true, Copied: 0, Failed: 0, Skipped: skipped})
			a.audit("download", req.RemotePath+" → "+localDir, "已存在(跳过)", "skip", req.Session)
			return
		}
		// 清理上次的残缺残留（0 字节 / 大小不符 / 空目录），downloadOneFile 内 os.Create 会截断重写
		if _, se := os.Stat(topTarget); se == nil {
			_ = os.RemoveAll(topTarget)
		}
	}
	// 目录下载：本机端先建立完整目录树（顶层同名目录 + 各子目录，含空目录）。
	// 各目录的远端权限只收集，等全部内容下载完再按深→浅倒序恢复（见 perm.go 约束 1）。
	var dirPerms []permItem
	if isDir {
		prefix := filepath.Join(localDir, filepath.FromSlash(top))
		if err := os.MkdirAll(prefix, 0o755); err != nil {
			failed++
			writeXferLine(w, xferLine{File: top, Index: 0, Total: len(items), Error: err.Error()})
		}
		for _, d := range dirs {
			lp := prefix
			label := top
			if d.Rel != "" {
				lp = filepath.Join(prefix, filepath.FromSlash(d.Rel))
				label = d.Rel
			}
			if err := os.MkdirAll(lp, 0o755); err != nil {
				failed++
				writeXferLine(w, xferLine{File: label, Index: 0, Total: len(items), Error: err.Error()})
				continue
			}
			if d.Mode != 0 {
				dirPerms = append(dirPerms, permItem{Path: lp, Mode: d.Mode})
			}
		}
	}
	prog := newXferProgress(ctx, w, totalItemBytes(items))
	for i, it := range items {
		if prog.aborted() {
			break
		}
		// 目录下载：内容落在 localDir/top/ 之下，保留源目录名；文件下载：直接落在 localDir。
		prefix := localDir
		if isDir {
			prefix = filepath.Join(localDir, filepath.FromSlash(top))
		}
		localTarget := filepath.Join(prefix, filepath.FromSlash(it.Rel))
		if err := os.MkdirAll(filepath.Dir(localTarget), 0o755); err != nil {
			failed++
			writeXferLine(w, xferLine{File: it.Rel, Index: i + 1, Total: len(items), Error: err.Error()})
			continue
		}
		n, doneAlready, e := downloadOneFile(ctx, sess, it, localTarget, it.Size, req.Resume, prog)
		switch {
		case e != nil:
			if ctx.Err() != nil {
				writeXferLine(w, xferDone{Done: true, Copied: copied, Failed: failed, Skipped: skipped, Aborted: true})
				a.audit("download", req.RemotePath+" → "+localDir, "已中止", "abort", req.Session)
				return
			}
			failed++
			writeXferLine(w, xferLine{File: it.Rel, Index: i + 1, Total: len(items), Error: e.Error()})
		case doneAlready:
			copied++
			writeXferLine(w, xferLine{File: it.Rel, Index: i + 1, Total: len(items), OK: true, Resumed: true})
		default:
			copied++
			writeXferLine(w, xferLine{File: it.Rel, Index: i + 1, Total: len(items), OK: true})
		}
		// 写入端已关闭，此时按远端源权限恢复（Windows 只映射只读位）
		if e == nil && it.Mode != 0 {
			applyLocalPerm(localTarget, it.Mode, "下载")
		}
		prog.finishFile(n)
	}
	// 中止（客户端断开/取消）时不恢复目录权限：留下可写权限，续传才能继续写入
	if ctx.Err() == nil {
		applyDirPerms(dirPerms, func(p string, m os.FileMode) { applyLocalPerm(p, m, "下载") }, "下载")
	}
	aborted := ctx.Err() != nil
	writeXferLine(w, xferDone{Done: true, Copied: copied, Failed: failed, Skipped: skipped, Aborted: aborted})
	if aborted {
		a.audit("download", req.RemotePath+" → "+localDir, "已中止", "abort", req.Session)
		return
	}
	detail := "文件"
	if isDir {
		detail = "目录(" + strconv.Itoa(len(items)) + "项)"
	}
	a.audit("download", req.RemotePath+" → "+localDir, detail, result2str(failed == 0), req.Session)
}

// downloadOneFile 下载远端单个文件到本地 localTarget，支持断点续传。
// 返回 (本次实际写入字节数, 本地已完整存在而跳过, error)。
func downloadOneFile(ctx context.Context, sess *sshx.Session, it xferItem, localTarget string, remoteSize int64, resume bool, prog *xferProgress) (int64, bool, error) {
	if rfi, err := sess.Stat(it.Src); err == nil {
		remoteSize = rfi.Size()
	}
	offset := int64(0)
	if resume {
		if lfi, err := os.Stat(localTarget); err == nil && !lfi.IsDir() {
			ls := lfi.Size()
			if ls == remoteSize { // 已下载完整
				return 0, true, nil
			}
			if ls > 0 && ls < remoteSize {
				offset = ls
			}
		}
	}

	rf, err := sess.Open(it.Src)
	if err != nil {
		return 0, false, err
	}
	defer rf.Close()
	var lf *os.File
	if offset > 0 {
		if _, err := rf.Seek(offset, io.SeekStart); err != nil {
			return 0, false, err
		}
		lf, err = os.OpenFile(localTarget, os.O_WRONLY|os.O_CREATE, 0o644) // 不截断，随后定位到断点
		if err == nil {
			if _, err = lf.Seek(offset, io.SeekStart); err != nil {
				lf.Close()
				return 0, false, err
			}
		}
	} else {
		lf, err = os.Create(localTarget) // 截断重写，避免残留旧内容
	}
	if err != nil {
		return 0, false, err
	}
	defer lf.Close()
	sent := int64(0)
	prog.emit(it.Rel, offset, remoteSize, true) // 续传时起始进度即为已有偏移量
	err = copyStream(ctx, lf, rf, func(n int64) {
		sent += n
		prog.emit(it.Rel, offset+sent, remoteSize, false)
	})
	if err != nil {
		return sent, false, err
	}
	prog.emit(it.Rel, offset+sent, remoteSize, true)
	return sent, false, nil
}

// localTargetComplete 判断本机已存在的目标是否已是「完整副本」，用于非覆盖模式下的跳过判定。
//
//   - 目录：需非空（含至少一项文件或子目录）才视为完整；
//   - 文件：需本地大小与远端大小一致且 >0。0 字节或大小不符视为上次传输中断遗留的残缺文件。
//
// 返回 false 时调用方应清理该残留并重写，避免「复制成功但字节数为 0」的假象。
// 远端不可达或大小未知时退化为「存在即视为完整」，保守不覆盖，避免误删用户已有文件。
func localTargetComplete(sess *sshx.Session, remotePath, localTarget string) bool {
	li, err := os.Stat(localTarget)
	if err != nil {
		return false
	}
	if li.IsDir() {
		ent, e := os.ReadDir(localTarget)
		return e == nil && len(ent) > 0
	}
	if ri, e := sess.Stat(remotePath); e == nil && !ri.IsDir() {
		rs := ri.Size()
		if rs > 0 {
			return li.Size() == rs
		}
	}
	return true
}

// result2str 把成败布尔转为审计 detail 描述。
func result2str(ok bool) string {
	if ok {
		return "ok"
	}
	return "error"
}
