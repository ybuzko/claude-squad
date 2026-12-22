package notify

import (
	"context"
	"os/exec"
	"runtime"
	"time"
)

// OpenURL opens url in the default browser.
func OpenURL(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return runRetrying(ctx, func() (*exec.Cmd, error) {
		switch {
		case runtime.GOOS == "darwin":
			return exec.CommandContext(ctx, "open", url), nil
		case isWSL():
			return powerShell(ctx, "$ErrorActionPreference = 'Stop'\nStart-Process "+powerShellString(url))
		default:
			return exec.CommandContext(ctx, "xdg-open", url), nil
		}
	})
}
