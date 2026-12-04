// Package notify shows desktop notifications: a Windows toast through PowerShell when
// running under WSL, Notification Center on macOS, notify-send on other Linux desktops.
package notify

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"
)

// ErrUnsupported means there is no way to show a notification here.
var ErrUnsupported = errors.New("no desktop notification method found (powershell.exe, osascript or notify-send)")

// windowsPowerShell is where powershell.exe lives when WSL's interop does not put the
// Windows directories on PATH.
const windowsPowerShell = "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"

// powerShellAppID is Windows PowerShell's AppUserModelID. A toast must name an app
// registered with Windows; this one is on every Windows install, so the toast shows up
// as coming from Windows PowerShell.
const powerShellAppID = `{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe`

// Send shows a notification with a title and body. session, if not empty, is the cs
// session it is about: on Windows, once SetupClick has run, clicking the toast selects
// that session in cs and brings its terminal forward. It blocks until the notifier has
// handed it over, at most a few seconds per try.
func Send(ctx context.Context, title, body, session string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return runRetrying(ctx, func() (*exec.Cmd, error) { return command(ctx, title, body, session) })
}

// interopRetries is how many times a Windows program is started when WSL interop fails
// to launch it ("UtilAcceptVsock: accept4 failed 110"), which happens often enough
// under load to drop about one notification in three. Those failures happen before
// the program runs, so a retry never shows a toast twice.
const interopRetries = 5

// runRetrying runs the command build makes, again after a WSL interop launch failure.
func runRetrying(ctx context.Context, build func() (*exec.Cmd, error)) error {
	var err error
	for try := 0; try < interopRetries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(time.Duration(try) * 2 * time.Second):
			}
		}
		var cmd *exec.Cmd
		cmd, err = build()
		if err != nil {
			return err
		}
		out, runErr := cmd.CombinedOutput()
		if runErr == nil {
			return nil
		}
		err = fmt.Errorf("%s: %v: %s", cmd.Path, runErr, strings.TrimSpace(string(out)))
		if !strings.Contains(string(out), "UtilAcceptVsock") {
			return err
		}
	}
	return err
}

func command(ctx context.Context, title, body, session string) (*exec.Cmd, error) {
	switch {
	case runtime.GOOS == "darwin":
		script := fmt.Sprintf("display notification %s with title %s", appleScriptString(body), appleScriptString(title))
		return exec.CommandContext(ctx, "osascript", "-e", script), nil
	case isWSL():
		launch := ""
		if session != "" && clickReady.Load() {
			launch = clickURI(session)
		}
		return powerShell(ctx, toastScript(title, body, launch))
	default:
		ns, err := exec.LookPath("notify-send")
		if err != nil {
			return nil, ErrUnsupported
		}
		return exec.CommandContext(ctx, ns, "--app-name=cs", title, body), nil
	}
}

// powerShell runs a script with Windows PowerShell from WSL.
func powerShell(ctx context.Context, script string) (*exec.Cmd, error) {
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		if _, statErr := os.Stat(windowsPowerShell); statErr != nil {
			return nil, ErrUnsupported
		}
		ps = windowsPowerShell
	}
	cmd := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShell(script))
	// Started from a Linux directory, Windows programs run in a UNC path and some
	// warn about it; a Windows drive avoids that.
	if _, err := os.Stat("/mnt/c"); err == nil {
		cmd.Dir = "/mnt/c"
	}
	return cmd, nil
}

func isWSL() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	_, err := os.Stat("/proc/sys/fs/binfmt_misc/WSLInterop")
	return err == nil
}

// toastScript is the PowerShell that shows a toast through the Windows Runtime API.
// launch, if not empty, is the URI a click on the toast opens.
func toastScript(title, body, launch string) string {
	var x strings.Builder
	x.WriteString(`<toast`)
	if launch != "" {
		x.WriteString(` activationType="protocol" launch="`)
		xml.EscapeText(&x, []byte(launch))
		x.WriteString(`"`)
	}
	x.WriteString(`><visual><binding template="ToastGeneric">`)
	for _, text := range []string{title, body} {
		if text == "" {
			continue
		}
		x.WriteString("<text>")
		xml.EscapeText(&x, []byte(text))
		x.WriteString("</text>")
	}
	x.WriteString(`</binding></visual></toast>`)
	return strings.Join([]string{
		`$ErrorActionPreference = 'Stop'`,
		`[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] > $null`,
		`[Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType = WindowsRuntime] > $null`,
		`$xml = New-Object Windows.Data.Xml.Dom.XmlDocument`,
		`$xml.LoadXml(` + powerShellString(x.String()) + `)`,
		`$toast = New-Object Windows.UI.Notifications.ToastNotification $xml`,
		`[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier(` + powerShellString(powerShellAppID) + `).Show($toast)`,
	}, "\n")
}

// powerShellString quotes s as a PowerShell literal string.
func powerShellString(s string) string {
	// Besides ', PowerShell treats the typographic single quotes as quote characters.
	r := strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛")
	return "'" + r.Replace(s) + "'"
}

// encodePowerShell encodes a script for -EncodedCommand (base64 of UTF-16LE), which
// sidesteps quoting it for the Windows command line.
func encodePowerShell(script string) string {
	units := utf16.Encode([]rune(script))
	b := make([]byte, 2*len(units))
	for k, u := range units {
		b[2*k] = byte(u)
		b[2*k+1] = byte(u >> 8)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func appleScriptString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(s) + `"`
}
