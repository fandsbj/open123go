//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"strings"
)

const launchAgentID = "com.123go.agent"

// launchAgentPath 返回 LaunchAgents plist 路径。
func launchAgentPath() string {
	return filepath.Join(os.Getenv("HOME"), "Library", "LaunchAgents", launchAgentID+".plist")
}

// autoStartEnabled 返回是否已配置开机自启（plist 存在且 RunAtLoad 为 true）。
func autoStartEnabled() bool {
	data, err := os.ReadFile(launchAgentPath())
	if err != nil {
		return false
	}
	return strings.Contains(string(data), "<key>RunAtLoad</key>") &&
		strings.Contains(string(data), "<true/>")
}

// setAutoStart 写入/删除 LaunchAgents plist。
func setAutoStart(enable bool) error {
	fp := launchAgentPath()
	if !enable {
		_ = os.Remove(fp)
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	content := "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
		"<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n" +
		"<plist version=\"1.0\">\n" +
		"<dict>\n" +
		"  <key>Label</key>\n" +
		"  <string>" + launchAgentID + "</string>\n" +
		"  <key>ProgramArguments</key>\n" +
		"  <array>\n" +
		"    <string>" + xmlEscape(exe) + "</string>\n" +
		"  </array>\n" +
		"  <key>RunAtLoad</key>\n" +
		"  <true/>\n" +
		"  <key>ProcessType</key>\n" +
		"  <string>Interactive</string>\n" +
		"</dict>\n" +
		"</plist>\n"
	return os.WriteFile(fp, []byte(content), 0o644)
}

// xmlEscape 转义 plist 字符串中的特殊字符。
func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return r.Replace(s)
}
