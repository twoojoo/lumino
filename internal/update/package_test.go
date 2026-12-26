package update

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSignedPackage(t *testing.T) {
	for _, v := range []string{"0.3.0", "1.0.0-rc1", "1.0.0-rc.2"} {
		sums := map[string]string{"THIRD_PARTY_NOTICES.txt": "x"}
		for _, k := range []Kind{KindDeb, KindRPM, KindAppImage, KindTarball} {
			sums[assetName(k, v)] = "x"
		}
		for _, k := range []Kind{KindDeb, KindRPM} {
			if n, got := signedPackage(k, sums); n != assetName(k, v) || got != v {
				t.Errorf("%s: %q %q", v, n, got)
			}
		}
	}
}

// The root side trusts only what the release key signed.
func TestInstallPackageAsRoot(t *testing.T) {
	priv := testKey(t)
	var ran []string
	old := runRoot
	runRoot = func(name string, args ...string) error {
		file := args[len(args)-1]
		b, err := os.ReadFile(file)
		ran = append(ran, name+" "+filepath.Base(file)+" "+string(b))
		return err
	}
	defer func() { runRoot = old }()

	name := assetName(KindDeb, "9.9.9")
	good := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("PKG")), name)
	for _, c := range []struct {
		label, pkg, sums, signed, current, want string
	}{
		{"good", "PKG", good, good, "0.4.0", ""},
		{"other content", "EVIL", good, good, "0.4.0", "checksum mismatch"},
		{"unsigned list", "EVIL", fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("EVIL")), name), good, "0.4.0", "not signed"},
		{"downgrade", "PKG", good, good, "10.0.0", "not newer"},
		{"dev build", "PKG", good, good, "dev", "not newer"},
	} {
		ran = nil
		dir := t.TempDir()
		file := func(n, s string) string {
			p := filepath.Join(dir, n)
			if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(c.signed)))
		err := InstallPackage([]string{"deb", file("pkg", c.pkg), file("sums", c.sums), file("sig", sig)}, c.current)
		if c.want == "" {
			if err != nil || len(ran) != 1 || ran[0] != "apt-get "+name+" PKG" {
				t.Errorf("%s: %v %q", c.label, err, ran)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) || len(ran) != 0 {
			t.Errorf("%s: %v %q", c.label, err, ran)
		}
	}
}

// The user side: what the exit codes of pkexec become.
func TestPackagePrompt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	priv := testKey(t)
	fakeRelease(t, "9.9.9", map[string][]byte{assetName(KindDeb, "9.9.9"): []byte("PKG")}, priv)
	rel, err := Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	old := pkexecCommand
	defer func() { pkexecCommand = old }()
	for _, c := range []struct {
		script string
		is     error
		text   string
	}{
		{`[ "$1" = deb ] && [ "$(cat "$2")" = PKG ] && [ -s "$3" ] && [ -s "$4" ]`, nil, ""},
		{"exit 126", ErrCancelled, ""},
		{"echo No authentication agent found. >&2; exit 127", ErrNoPrompt, ""},
		{"echo Not authorized >&2; exit 127", nil, "Not authorized"},
		{"echo dpkg is broken >&2; exit 1", nil, "dpkg is broken"},
	} {
		pkexecCommand = func(ctx context.Context, args ...string) *exec.Cmd {
			return exec.CommandContext(ctx, "sh", append([]string{"-c", c.script, "sh"}, args...)...)
		}
		err := Install(context.Background(), rel, Plan{Kind: KindDeb, Target: "/usr/bin/lumino"}, nil)
		switch {
		case c.is != nil:
			if !errors.Is(err, c.is) {
				t.Errorf("%s: %v", c.script, err)
			}
		case c.text == "" && err != nil, c.text != "" && (err == nil || !strings.Contains(err.Error(), c.text)):
			t.Errorf("%s: %v", c.script, err)
		}
	}
}
