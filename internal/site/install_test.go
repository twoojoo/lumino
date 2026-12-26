package site

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/update"
)

func TestDownloadPage(t *testing.T) {
	if update.DownloadPage != DefaultURL+"download/" {
		t.Errorf("the app opens %s", update.DownloadPage)
	}
	dir, _ := build(t)
	page := read(t, dir, "download/index.html")
	for _, cmd := range []string{
		">curl -fsSL " + DefaultURL + "install.sh | sh</code>",
		">irm " + DefaultURL + "install.ps1 | iex</code>",
	} {
		if !strings.Contains(page, cmd) {
			t.Errorf("download page without %s", cmd)
		}
	}
	if sh := read(t, dir, "install.sh"); !strings.Contains(sh, `PUBLIC_KEY="`+update.PublicKey+`"`) {
		t.Error("install.sh has another release key")
	}
	// Windows PowerShell reads scripts without a BOM as ANSI
	for _, b := range []byte(read(t, dir, "install.ps1")) {
		if b > 126 {
			t.Fatal("install.ps1 is not ASCII")
		}
	}
}

// TestInstallScript runs install.sh against a fake release: curl is replaced
// by a script that serves a directory.
func TestInstallScript(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("linux/amd64 only")
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(read(t, "static", "install.sh"), update.PublicKey, base64.StdEncoding.EncodeToString(pub), 1)
	const name = "lumino-9.9.9-linux-amd64"
	const good = "echo lumino 9.9.9"

	// prev: home of an earlier run, "" for a new one
	run := func(t *testing.T, prev, goos, binary string, tamper func(rel string)) (home, out string, err error) {
		t.Helper()
		tmp := t.TempDir()
		rel, bin := filepath.Join(tmp, "rel"), filepath.Join(tmp, "bin")
		if home = prev; home == "" {
			home = filepath.Join(tmp, "my home")
		}
		for _, d := range []string{rel, bin, home} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write := func(p, s string, mode os.FileMode) {
			t.Helper()
			if err := os.WriteFile(p, []byte(s), mode); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(bin, "curl"), `#!/bin/sh
while [ $# -gt 1 ]; do [ "$1" = -o ] && out="$2"; shift; done
cp "$REL/${1##*/}" "$out"
`, 0o755)
		// the package managers of this machine must not be asked or run
		for _, c := range []string{"dpkg-query", "rpm", "sudo", "apt-get", "dnf"} {
			write(filepath.Join(bin, c), "#!/bin/sh\nexit 1\n", 0o755)
		}
		pkgName := name + ".tar.gz"
		if goos == "Darwin" {
			pkgName = "lumino-9.9.9-macos-universal.zip"
			write(filepath.Join(bin, "uname"), "#!/bin/sh\necho Darwin\n", 0o755)
			write(filepath.Join(bin, "sw_vers"), "#!/bin/sh\necho 14.5\n", 0o755)
			// ditto -x -k <archive> <dir>: the archive is the tar.gz made here
			write(filepath.Join(bin, "ditto"), `#!/bin/sh
mkdir -p "$4/Lumino.app/Contents/MacOS" && tar -xzf "$3" -C "$4/Lumino.app/Contents/MacOS" --strip-components=1
`, 0o755)
		}
		var pkg bytes.Buffer
		gz := gzip.NewWriter(&pkg)
		tw := tar.NewWriter(gz)
		for _, f := range [][2]string{
			{"lumino", "#!/bin/sh\n" + binary + "\n"},
			{"lumino.desktop", "[Desktop Entry]\nExec=lumino %U\nIcon=lumino\n"},
			{"lumino-256.png", "png"}, {"THIRD_PARTY_NOTICES.txt", "notices"},
		} {
			_ = tw.WriteHeader(&tar.Header{Name: name + "/" + f[0], Mode: 0o755, Size: int64(len(f[1])), Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte(f[1]))
		}
		tw.Close()
		gz.Close()
		write(filepath.Join(rel, pkgName), pkg.String(), 0o644)
		sums := fmt.Sprintf("%064d  lumino-9.9.9-windows-amd64.zip\n%x  %s\n", 0, sha256.Sum256(pkg.Bytes()), pkgName)
		write(filepath.Join(rel, "SHA256SUMS.txt"), sums, 0o644)
		write(filepath.Join(rel, "SHA256SUMS.txt.sig"), base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(sums)))+"\n", 0o644)
		if tamper != nil {
			tamper(rel)
		}
		cmd := exec.Command("sh")
		cmd.Stdin = strings.NewReader(script)
		cmd.Env = []string{"HOME=" + home, "REL=" + rel, "PATH=" + bin + ":" + os.Getenv("PATH")}
		b, err := cmd.CombinedOutput()
		return home, string(b), err
	}
	appendTo := func(rel, file string) {
		f, err := os.OpenFile(filepath.Join(rel, file), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		_, _ = f.WriteString("x")
	}
	refused := func(t *testing.T, home, out string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("err %v, output:\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(home, ".local")); err == nil {
			t.Error("something was installed")
		}
	}

	t.Run("install", func(t *testing.T) {
		home, out, err := run(t, "", "Linux", good, nil)
		if err != nil || !strings.Contains(out, "Installed lumino 9.9.9") {
			t.Fatalf("%v\n%s", err, out)
		}
		desktop := read(t, home, ".local/share/applications/lumino.desktop")
		if want := `Exec="` + home + `/.local/bin/lumino" %U`; !strings.Contains(desktop, want) {
			t.Errorf("no %s in\n%s", want, desktop)
		}
		read(t, home, ".local/share/icons/hicolor/256x256/apps/lumino.png")
	})
	noLeftovers := func(t *testing.T, dir string, want ...string) {
		t.Helper()
		ee, _ := os.ReadDir(dir)
		var got []string
		for _, e := range ee {
			got = append(got, e.Name())
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s has %q, want %q", dir, got, want)
		}
	}
	t.Run("update", func(t *testing.T) {
		home, out, err := run(t, "", "Linux", "echo lumino 9.9.8", nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		// a version that doesn't start leaves the installed one
		if _, out, err = run(t, home, "Linux", "echo missing library; exit 127", nil); err == nil || !strings.Contains(out, "missing library") {
			t.Errorf("%v\n%s", err, out)
		}
		if b := read(t, home, ".local/bin/lumino"); !strings.Contains(b, "9.9.8") {
			t.Errorf("a broken version was installed: %s", b)
		}
		if _, out, err = run(t, home, "Linux", good, nil); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if b := read(t, home, ".local/bin/lumino"); !strings.Contains(b, "9.9.9") {
			t.Errorf("not updated: %s", b)
		}
		noLeftovers(t, filepath.Join(home, ".local/bin"), "lumino")
	})
	t.Run("macos", func(t *testing.T) { // in ~/Applications: Linux has no /Applications
		const bin = "Applications/Lumino.app/Contents/MacOS/lumino"
		home, out, err := run(t, "", "Darwin", "echo lumino 9.9.8", nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if _, out, err = run(t, home, "Darwin", "exit 1", nil); err == nil || !strings.Contains(read(t, home, bin), "9.9.8") {
			t.Errorf("a broken version was installed: %v\n%s", err, out)
		}
		if _, out, err = run(t, home, "Darwin", good, nil); err != nil || !strings.Contains(read(t, home, bin), "9.9.9") {
			t.Errorf("not updated: %v\n%s", err, out)
		}
		noLeftovers(t, filepath.Join(home, "Applications"), "Lumino.app")
	})
	t.Run("checksum", func(t *testing.T) {
		home, out, err := run(t, "", "Linux", good, func(rel string) { appendTo(rel, name+".tar.gz") })
		refused(t, home, out, err, "checksum mismatch")
	})
	t.Run("signature", func(t *testing.T) {
		if v, _ := exec.Command("openssl", "version").Output(); !strings.HasPrefix(string(v), "OpenSSL 3") {
			t.Skip("no OpenSSL 3")
		}
		home, out, err := run(t, "", "Linux", good, func(rel string) { appendTo(rel, "SHA256SUMS.txt") })
		refused(t, home, out, err, "not signed by the Lumino release key")
	})
	t.Run("missing package", func(t *testing.T) {
		home, out, err := run(t, "", "Linux", good, func(rel string) {
			sums := fmt.Sprintf("%064d  lumino-9.9.9-linux-arm64.tar.gz\n", 0)
			_ = os.WriteFile(filepath.Join(rel, "SHA256SUMS.txt"), []byte(sums), 0o644)
			_ = os.WriteFile(filepath.Join(rel, "SHA256SUMS.txt.sig"), []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(sums)))), 0o644)
		})
		refused(t, home, out, err, "no package for this system")
	})
}
