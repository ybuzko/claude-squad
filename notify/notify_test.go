package notify

import (
	"encoding/base64"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToastScriptEscapesText(t *testing.T) {
	script := toastScript("TSA-1 needs you", `Allow "rm" in <dir> & Bob's file`, "")
	assert.Contains(t, script, `<text>TSA-1 needs you</text>`)
	// XML-escaped, then ' doubled for the PowerShell literal.
	assert.Contains(t, script, `<text>Allow &#34;rm&#34; in &lt;dir&gt; &amp; Bob&#39;s file</text>`)
	assert.NotContains(t, script, "Bob's")
}

func TestPowerShellStringDoublesQuotes(t *testing.T) {
	assert.Equal(t, `'it''s'`, powerShellString("it's"))
	assert.Equal(t, "'a’’b'", powerShellString("a’b"))
}

func TestEncodePowerShellIsUTF16LEBase64(t *testing.T) {
	enc := encodePowerShell("é ok")
	raw, err := base64.StdEncoding.DecodeString(enc)
	require.NoError(t, err)
	units := make([]uint16, len(raw)/2)
	for k := range units {
		units[k] = uint16(raw[2*k]) | uint16(raw[2*k+1])<<8
	}
	assert.Equal(t, "é ok", string(utf16.Decode(units)))
}

func TestAppleScriptString(t *testing.T) {
	assert.Equal(t, `"say \"hi\" \\ bye"`, appleScriptString(`say "hi" \ bye`))
	assert.False(t, strings.Contains(appleScriptString("x"), "'"))
}

func TestToastScriptCarriesTheClickLink(t *testing.T) {
	script := toastScript("t", "b", SessionLink("Aritzia tracker & co"))
	assert.Contains(t, script, `<toast activationType="protocol" launch="cs-focus:Aritzia%20tracker%20&amp;%20co">`)
	assert.Contains(t, toastScript("t", "b", ""), "<toast><visual>")
}

func TestClickScriptEmbedsPathsAsJSStrings(t *testing.T) {
	js := clickScript(`\\wsl.localhost\Ubuntu\home\me\.claude-squad\focus-request`, WindowTitle)
	assert.Contains(t, js, `"\\\\wsl.localhost\\Ubuntu\\home\\me\\.claude-squad\\focus-request"`)
	assert.Contains(t, js, `sh.AppActivate("cs (claude-squad)")`)
	assert.Contains(t, js, `/^cs-focus:(\/\/)?/i`)
}

func TestRegisterScriptQuotesTheCommand(t *testing.T) {
	ps := registerScript(`"C:\Windows\System32\wscript.exe" //B "\\wsl.localhost\x\cs-focus.js" "%1"`)
	assert.Contains(t, ps, `HKCU:\Software\Classes\cs-focus`)
	assert.Contains(t, ps, `'URL Protocol'`)
	assert.Contains(t, ps, `-Value '"C:\Windows\System32\wscript.exe" //B "\\wsl.localhost\x\cs-focus.js" "%1"'`)
}

func TestDecodeClickRequest(t *testing.T) {
	assert.Equal(t, "TSA-450", DecodeClickRequest([]byte("TSA-450\r\n")))
	units := utf16.Encode([]rune("Café tracker"))
	raw := []byte{0xFF, 0xFE}
	for _, u := range units {
		raw = append(raw, byte(u), byte(u>>8))
	}
	assert.Equal(t, "Café tracker", DecodeClickRequest(raw))
}
