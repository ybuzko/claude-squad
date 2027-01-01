package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"unicode/utf16"
)

// Clicking a Windows toast opens a cs-focus:<session> URI. SetupClick registers that
// scheme for the current Windows user (HKCU, no admin) to run cs-focus.js with
// wscript.exe, which has no console window to flash. The script writes the session
// name to the request file, where the running cs picks it up and selects the session,
// and brings the cs terminal forward: the window titled WindowTitle (cs sets it), or
// else any Windows Terminal window.

// clickScheme is the URI scheme a toast click opens.
const clickScheme = "cs-focus"

// WindowTitle is the terminal title cs sets so a toast click can find its window.
// Specific enough that no other window's title starts with it.
const WindowTitle = "cs (claude-squad)"

// clickScriptName is the script the scheme runs, kept next to the request file.
const clickScriptName = "cs-focus.js"

// clickReady is set once the scheme is registered; until then toasts carry no link, as
// clicking an unregistered scheme makes Windows offer to find an app for it.
var clickReady atomic.Bool

// ClickSupported reports whether toasts can be made clickable here (Windows via WSL).
func ClickSupported() bool { return isWSL() }

// SetupClick writes the click script to dir and registers the cs-focus: scheme to run
// it. A clicked toast then writes its session's name to requestPath.
func SetupClick(ctx context.Context, dir, requestPath string) error {
	if !ClickSupported() {
		return ErrUnsupported
	}
	scriptPath := filepath.Join(dir, clickScriptName)
	winScript, err := windowsPath(ctx, scriptPath)
	if err != nil {
		return err
	}
	winRequest, err := windowsPath(ctx, requestPath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(scriptPath, []byte(clickScript(winRequest, WindowTitle)), 0o644); err != nil {
		return err
	}
	command := fmt.Sprintf(`"%s" //B //Nologo "%s" "%%1"`, `C:\Windows\System32\wscript.exe`, winScript)
	if err := runRetrying(ctx, func() (*exec.Cmd, error) { return powerShell(ctx, registerScript(command)) }); err != nil {
		return err
	}
	clickReady.Store(true)
	return nil
}

// windowsPath is the Windows path of a WSL file, e.g. \\wsl.localhost\Ubuntu\home\...
func windowsPath(ctx context.Context, path string) (string, error) {
	out, err := exec.CommandContext(ctx, "wslpath", "-w", path).Output()
	if err != nil {
		return "", fmt.Errorf("wslpath -w %s: %w", path, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// SessionLink is the link that selects a session in cs and brings its terminal forward,
// once SetupClick has run.
func SessionLink(session string) string {
	return clickScheme + ":" + url.PathEscape(session)
}

// registerScript is the PowerShell that registers the scheme to run command.
func registerScript(command string) string {
	key := `HKCU:\Software\Classes\` + clickScheme
	return strings.Join([]string{
		`$ErrorActionPreference = 'Stop'`,
		`$k = ` + powerShellString(key),
		`New-Item -Path "$k\shell\open\command" -Force | Out-Null`,
		`Set-ItemProperty -Path $k -Name '(default)' -Value 'URL:cs session'`,
		`Set-ItemProperty -Path $k -Name 'URL Protocol' -Value ''`,
		`Set-ItemProperty -Path "$k\shell\open\command" -Name '(default)' -Value ` + powerShellString(command),
	}, "\n")
}

// clickScript is the JScript the scheme runs with the clicked URI as its argument.
func clickScript(requestPath, title string) string {
	return `// Written by cs (claude-squad); runs when a cs notification is clicked.
var uri = WScript.Arguments.length > 0 ? WScript.Arguments(0) : "";
var name = decodeURIComponent(uri.replace(/^` + clickScheme + `:(\/\/)?/i, "").replace(/\/+$/, ""));
if (name !== "") {
  var fso = new ActiveXObject("Scripting.FileSystemObject");
  var f = fso.CreateTextFile(` + jsString(requestPath) + `, true, true);
  f.Write(name);
  f.Close();
}
var sh = new ActiveXObject("WScript.Shell");
if (!sh.AppActivate(` + jsString(title) + `)) {
  var procs = GetObject("winmgmts:").ExecQuery("select ProcessId from Win32_Process where Name = 'WindowsTerminal.exe'");
  for (var e = new Enumerator(procs); !e.atEnd(); e.moveNext()) {
    if (sh.AppActivate(e.item().ProcessId)) break;
  }
}
`
}

// jsString quotes s as a JavaScript string literal (JSON is a subset of JScript's
// syntax; json.Marshal also escapes U+2028/U+2029).
func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// DecodeClickRequest reads the session name the click script wrote: UTF-16LE with a
// byte order mark (CreateTextFile's Unicode mode), or plain text.
func DecodeClickRequest(data []byte) string {
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE {
		data = data[2:]
		units := make([]uint16, len(data)/2)
		for k := range units {
			units[k] = uint16(data[2*k]) | uint16(data[2*k+1])<<8
		}
		return strings.TrimSpace(string(utf16.Decode(units)))
	}
	return strings.TrimSpace(string(data))
}
