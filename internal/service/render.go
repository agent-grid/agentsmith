package service

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

type unit struct {
	role        string
	binary      string
	account     string
	accountHome string
	home        string
	dataDir     string
	system      bool
	accounts    func(serviceControl) error // looks at those of the services before a keeper or a watch starts
}

func (u unit) args() []string {
	args := []string{u.binary, u.role, "run"}
	if u.role == "watch" {
		args = []string{u.binary, "keeper", "watch"}
	}
	if u.role == "server" {
		args = append(args, "--data-dir", u.dataDir)
	}
	return args
}

func (u unit) launchLabel() string {
	return "dev.agentsmith." + u.role
}

func (u unit) unitName() string {
	return "agentsmith-" + u.role + ".service"
}

func renderPlist(u unit) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	writePlistString(&b, "Label", u.launchLabel())
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, arg := range u.args() {
		writeXMLString(&b, "    ", arg)
	}
	b.WriteString("  </array>\n")
	if u.system {
		writePlistString(&b, "UserName", u.account)
	}
	b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
	b.WriteString("    <key>HOME</key>\n")
	writeXMLString(&b, "    ", u.accountHome)
	if u.role == "agent" {
		b.WriteString("    <key>AGENTSMITH_HOME</key>\n")
		writeXMLString(&b, "    ", u.home)
	}
	b.WriteString("  </dict>\n")
	if u.role != "agent" {
		b.WriteString("  <key>Umask</key>\n  <integer>63</integer>\n")
	}
	b.WriteString("  <key>KeepAlive</key>\n  <true/>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>AbandonProcessGroup</key>\n  <true/>\n")
	logPath := filepath.Join(u.home, "logs", u.role+".log")
	writePlistString(&b, "StandardOutPath", logPath)
	writePlistString(&b, "StandardErrorPath", logPath)
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

func writePlistString(b *bytes.Buffer, key, value string) {
	fmt.Fprintf(b, "  <key>%s</key>\n", key)
	writeXMLString(b, "  ", value)
}

func writeXMLString(b *bytes.Buffer, indent, value string) {
	fmt.Fprintf(b, "%s<string>", indent)
	_ = xml.EscapeText(b, []byte(value))
	b.WriteString("</string>\n")
}

func renderSystemd(u unit) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "[Unit]\nDescription=Agent Smith %s\n", u.role)
	if u.system {
		b.WriteString("After=network-online.target\nWants=network-online.target\n")
	}
	b.WriteString("\n[Service]\n")
	if u.system {
		fmt.Fprintf(&b, "User=%s\n", u.account)
	}
	b.WriteString("ExecStart=:")
	for i, arg := range u.args() {
		if i != 0 {
			b.WriteByte(' ')
		}
		writeSystemdArg(&b, arg)
	}
	b.WriteString("\nEnvironment=")
	writeSystemdArg(&b, "HOME="+u.accountHome)
	b.WriteByte('\n')
	if u.role == "agent" {
		b.WriteString("Environment=")
		writeSystemdArg(&b, "AGENTSMITH_HOME="+u.home)
		b.WriteByte('\n')
	}
	b.WriteString("Restart=always\nRestartSec=5s\nKillMode=process\n")
	if u.role != "agent" {
		b.WriteString("UMask=0077\n")
	}
	b.WriteString("\n[Install]\n")
	if u.system {
		b.WriteString("WantedBy=multi-user.target\n")
	} else {
		b.WriteString("WantedBy=default.target\n")
	}
	return b.Bytes()
}

var systemdEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%")

func writeSystemdArg(out io.Writer, s string) {
	fmt.Fprintf(out, "\"%s\"", systemdEscaper.Replace(s))
}
