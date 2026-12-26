// Package icloudpd holds tests for the script that updates the bundled icloudpd binaries.
package icloudpd

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeCurl serves files from $FAKE_ASSETS by the last part of the URL. It supports
// only the options that update.sh uses, and records each download in $FAKE_CURL_LOG.
const fakeCurl = `#!/usr/bin/env bash
out="" head="" format="" url=""
while [ $# -gt 0 ]; do
    case "$1" in
        -o) out="$2"; shift ;;
        -w) format="$2"; shift ;;
        -*I*) head=1 ;;
        -*) ;;
        *) url="$1" ;;
    esac
    shift
done
file="$FAKE_ASSETS/${url##*/}"
status=200
[ -f "$file" ] || status=404
if [ -n "$head" ]; then
    headers=$(printf 'HTTP/2 302 \r\ncontent-length: 0\r\n\r\nHTTP/2 %s \r\n' "$status")
    [ "$status" = 200 ] && headers="$headers
$(printf 'content-length: %s\r\n' "$(wc -c < "$file" | tr -d ' ')")"
    if [ -n "$out" ]; then printf '%s\n' "$headers" > "$out"; else printf '%s\n' "$headers"; fi
    [ -n "$format" ] && printf '%s' "$status"
    exit 0
fi
[ "$status" = 200 ] || exit 22
echo "${url##*/}" >> "$FAKE_CURL_LOG"
cat "$file" > "$out"
`

// binary returns a runnable stand-in for an icloudpd binary.
func binary(version, platform string) string {
	return "#!/bin/sh\n# " + platform + "\necho 'version:" + version + "'\n"
}

type fixture struct {
	t      *testing.T
	root   string
	binDir string
}

// newFixture sets up a copy of update.sh and a fake release of version that has
// the given assets.
func newFixture(t *testing.T, version string, assets ...string) *fixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("update.sh needs a Unix shell")
	}
	root := t.TempDir()
	f := &fixture{t: t, root: root, binDir: filepath.Join(root, "tools-bin", "icloudpd")}

	script, err := os.ReadFile("update.sh")
	if err != nil {
		t.Fatal(err)
	}
	f.write("tools-bin/icloudpd/update.sh", string(script))
	f.write("tools-bin/show-github-release-notes.sh", "#!/bin/sh\n")
	f.write("bin/curl", fakeCurl)
	for _, asset := range assets {
		f.write("assets/icloudpd-"+version+"-"+asset, binary(version, asset))
	}
	return f
}

func (f *fixture) write(name, content string) {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// run runs update.sh and returns its output and the names of the downloaded assets.
func (f *fixture) run(version string) (output, downloads string) {
	f.t.Helper()
	log := filepath.Join(f.root, "downloads.log")
	cmd := exec.Command("bash", filepath.Join(f.binDir, "update.sh"), version)
	cmd.Env = append(os.Environ(),
		"PATH="+filepath.Join(f.root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_ASSETS="+filepath.Join(f.root, "assets"),
		"FAKE_CURL_LOG="+log,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("update.sh failed: %v\n%s", err, out)
	}
	logged, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return string(out), string(logged)
}

func (f *fixture) assertInstalled(want map[string]string) {
	f.t.Helper()
	for name, content := range want {
		got, err := os.ReadFile(filepath.Join(f.binDir, name))
		if err != nil {
			f.t.Errorf("%s: %v", name, err)
			continue
		}
		if string(got) != content {
			f.t.Errorf("%s = %q, want %q", name, got, content)
		}
	}
}

// An update to 1.32.2, which has no macOS arm64 asset, used to stop after the first
// binaries. Running it again must finish the job, not trust the binaries that did update.
func TestUpdate_RepairsPartialInstall(t *testing.T) {
	const version, old = "1.32.2", "1.9.1" // lengths differ, so the file sizes do too
	f := newFixture(t, version, "linux-amd64", "linux-arm64", "macos-amd64", "windows-amd64.exe")
	for name, content := range map[string]string{
		"icloudpd-linux-amd64":       binary(version, "linux-amd64"),
		"icloudpd-linux-arm64":       binary(version, "linux-arm64"),
		"icloudpd-darwin-amd64":      binary(version, "macos-amd64"),
		"icloudpd-darwin-arm64":      binary(old, "macos-arm64"),
		"icloudpd-windows-amd64.exe": binary(old, "windows-amd64.exe"),
	} {
		f.write("tools-bin/icloudpd/"+name, content)
	}

	f.run(version)

	want := map[string]string{
		"icloudpd-linux-amd64":       binary(version, "linux-amd64"),
		"icloudpd-linux-arm64":       binary(version, "linux-arm64"),
		"icloudpd-darwin-amd64":      binary(version, "macos-amd64"),
		"icloudpd-darwin-arm64":      binary(version, "macos-amd64"),
		"icloudpd-windows-amd64.exe": binary(version, "windows-amd64.exe"),
	}
	f.assertInstalled(want)

	// The repaired install, fallback included, now counts as complete.
	if err := os.Remove(filepath.Join(f.root, "downloads.log")); err != nil {
		t.Fatal(err)
	}
	out, downloads := f.run(version)
	if !strings.Contains(out, "nothing to do") || downloads != "" {
		t.Errorf("second run downloaded %q, output:\n%s", downloads, out)
	}
	f.assertInstalled(want)
}
