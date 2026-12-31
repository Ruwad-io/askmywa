package service

import (
	"encoding/xml"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"askmywa/internal/config"
)

func testArgs() []string {
	return DaemonArgs("/opt/whatsapp mcp/askmywa", config.FromDataDir("/data dir/wm"), nil)
}

func TestDaemonArgs(t *testing.T) {
	args := testArgs()
	joined := strings.Join(args, "|")
	for _, want := range []string{"daemon", "--background", "--data-dir|/data dir/wm", "--send-root|" + filepath.Join("/data dir/wm", "files"), "--log-file"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args lack %q: %v", want, args)
		}
	}
}

func TestPlist(t *testing.T) {
	p := Plist(testArgs(), "/Users/x/Library/Logs/askmywa", "/Users/x")
	for _, want := range []string{"<string>com.askmywa.daemon</string>", "<key>KeepAlive</key>\n    <true/>", "<key>RunAtLoad</key>\n    <true/>", "<string>daemon</string>", "<string>/opt/whatsapp mcp/askmywa</string>", "launchd.log"} {
		if !strings.Contains(p, want) {
			t.Errorf("plist lacks %q", want)
		}
	}
	if err := xml.Unmarshal([]byte(strings.Replace(p, `<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`, "", 1)), new(struct{})); err != nil {
		t.Errorf("plist is not well-formed XML: %v", err)
	}
}

func TestSystemdUnit(t *testing.T) {
	u := SystemdUnit(append(testArgs(), "--send-root", `/a "b" 100%$x`))
	for _, want := range []string{`ExecStart="/opt/whatsapp mcp/askmywa" daemon --background --data-dir "/data dir/wm"`, "Restart=always", "WantedBy=default.target", `"/a \"b\" 100%%$$x"`} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q:\n%s", want, u)
		}
	}
}

func TestTaskXML(t *testing.T) {
	x := TaskXML([]string{`C:\Program Files\wm\askmywa.exe`, "daemon", "--data-dir", `C:\Users\A B\AppData\Local\askmywa`, "--x", `a"b`, "--y", `C:\dir\`}, `PC\A & B`)
	for _, want := range []string{
		`<Command>C:\Program Files\wm\askmywa.exe</Command>`,
		`<Arguments>daemon --data-dir &#34;C:\Users\A B\AppData\Local\askmywa&#34; --x &#34;a\&#34;b&#34; --y C:\dir\</Arguments>`,
		`<UserId>PC\A &amp; B</UserId>`,
		"<LogonTrigger>", "<RestartOnFailure>", "<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>",
	} {
		if !strings.Contains(x, want) {
			t.Errorf("task XML lacks %q:\n%s", want, x)
		}
	}
	var v struct {
		XMLName xml.Name `xml:"Task"`
	}
	if err := xml.Unmarshal([]byte(strings.Replace(x, `encoding="UTF-16"`, `encoding="UTF-8"`, 1)), &v); err != nil {
		t.Errorf("task XML is not well-formed: %v", err)
	}
}

func TestWindowsQuote(t *testing.T) {
	for in, want := range map[string]string{
		"plain":        "plain",
		"two words":    `"two words"`,
		`say "hi"`:     `"say \"hi\""`,
		`C:\dir with\`: `"C:\dir with\\"`,
		"":             `""`,
	} {
		if got := windowsQuote(in); got != want {
			t.Errorf("windowsQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUTF16File(t *testing.T) {
	b := utf16File("aé")
	if b[0] != 0xFF || b[1] != 0xFE {
		t.Fatal("missing BOM")
	}
	u := make([]uint16, (len(b)-2)/2)
	for i := range u {
		u[i] = uint16(b[2+2*i]) | uint16(b[3+2*i])<<8
	}
	if string(utf16.Decode(u)) != "aé" {
		t.Error("round trip failed")
	}
}

func TestStateString(t *testing.T) {
	if (State{}).String() != "not installed" || (State{Loaded: true, Running: true, PID: "4"}).String() != "running (pid 4)" {
		t.Error("State.String")
	}
}

func TestPlistAssociatesTheApp(t *testing.T) {
	app := "/Users/x/Applications/askmywa.app/Contents/MacOS/askmywa"
	p := Plist(DaemonArgs(app, config.FromDataDir("/d"), nil), "/l", "/Users/x")
	if !strings.Contains(p, "<key>AssociatedBundleIdentifiers</key>\n    <array>\n        <string>com.askmywa.app</string>") {
		t.Errorf("app binary: no AssociatedBundleIdentifiers:\n%s", p)
	}
	if strings.Contains(Plist(testArgs(), "/l", "/Users/x"), "AssociatedBundleIdentifiers") {
		t.Error("bare binary: AssociatedBundleIdentifiers should be absent")
	}
	if got := AppBundle(app); got != "/Users/x/Applications/askmywa.app" {
		t.Errorf("AppBundle = %q", got)
	}
}

// Restarting the service only helps when it runs this very program.
func TestStartsProgram(t *testing.T) {
	paths := config.FromDataDir("/d")
	for goos, render := range map[string]func(args []string) []byte{
		"darwin":  func(a []string) []byte { return []byte(Plist(a, "/l", "/Users/x")) },
		"linux":   func(a []string) []byte { return []byte(SystemdUnit(a)) },
		"windows": func(a []string) []byte { return utf16File(TaskXML(a, "x")) },
	} {
		mine := "/Claude Extensions/a & b/askmywa"
		definition := render(DaemonArgs(mine, paths, nil))
		if !startsProgram(goos, definition, mine) {
			t.Errorf("%s: not recognised", goos)
		}
		for _, other := range []string{"/usr/bin/askmywa", "/b/askmywa", mine + "2"} {
			if startsProgram(goos, definition, other) {
				t.Errorf("%s: %s taken for the installed program", goos, other)
			}
		}
	}
}
