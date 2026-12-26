package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// .deb and .rpm installs are updated by the package manager as root. The app
// downloads and verifies the package, then runs rootHelper through pkexec: the
// desktop asks for the password. The helper is `lumino InstallPackageFlag`,
// which trusts nothing of what the user's process did: it copies the files to
// a directory of root and verifies signature, checksum and version again.

// InstallPackageFlag is the first argument of the root side:
// lumino --install-package <deb|rpm> <package> <SHA256SUMS.txt> <signature>
const InstallPackageFlag = "--install-package"

// rootHelper is installed by the packages with a polkit action that names it
// (packaging/linux/lumino-update, io.github.twoojoo.lumino.policy).
const rootHelper = "/usr/lib/lumino/lumino-update"

var (
	// ErrCancelled: the password dialog was dismissed.
	ErrCancelled = errors.New("cancelled: the password was not given")
	// ErrNoPrompt: the system can't ask for the password.
	ErrNoPrompt = errors.New("this system can't ask for the administrator password here")
)

// replaced in tests
var (
	pkexecCommand = func(ctx context.Context, args ...string) *exec.Cmd {
		// no terminal prompt: lumino may have been started from one
		return exec.CommandContext(ctx, "pkexec", append([]string{"--disable-internal-agent", rootHelper}, args...)...)
	}
	runRoot = func(name string, args ...string) error {
		cmd := exec.Command(name, args...)
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "LC_ALL=C", "DEBIAN_FRONTEND=noninteractive"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %w\n%s", filepath.Base(name), err, lastLines(string(out), 4))
		}
		return nil
	}
)

// packagePlan is the plan of a copy owned by the package manager.
func packagePlan(exe string) Plan {
	kind := owner(exe)
	if kind == KindManual {
		return Plan{Reason: filepath.Dir(exe) + " is managed by the system: install the new version from the download page"}
	}
	if _, err := os.Stat("/run/ostree-booted"); err == nil {
		return Plan{Reason: "the packages of this system are updated with rpm-ostree"}
	}
	if _, err := exec.LookPath("pkexec"); err != nil {
		return Plan{Reason: "installed as a package: the download page has the command that updates it"}
	}
	if _, err := os.Stat(rootHelper); err != nil {
		return Plan{Reason: "installed as a package: the download page has the command that updates it"}
	}
	return Plan{Kind: kind, Target: exe}
}

// owner returns the kind of package that installed exe.
func owner(exe string) Kind {
	if out, err := exec.Command("dpkg-query", "-S", exe).Output(); err == nil && strings.HasPrefix(string(out), "lumino:") {
		return KindDeb
	}
	if out, err := exec.Command("rpm", "-qf", "--qf", "%{NAME}", exe).Output(); err == nil && string(out) == "lumino" {
		return KindRPM
	}
	return KindManual
}

func (k Kind) ext() string {
	if k == KindDeb {
		return "deb"
	}
	return "rpm"
}

// installPackage asks for the password and installs the verified package.
func installPackage(ctx context.Context, k Kind, pkg string, sums, sig []byte) error {
	dir := filepath.Dir(pkg)
	sumsFile, sigFile := filepath.Join(dir, sumsName), filepath.Join(dir, sigName)
	if err := os.WriteFile(sumsFile, sums, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(sigFile, sig, 0o600); err != nil {
		return err
	}
	out, err := pkexecCommand(ctx, k.ext(), pkg, sumsFile, sigFile).CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && exit.ExitCode() == 126: // see pkexec(1)
		return ErrCancelled
	case errors.As(err, &exit) && exit.ExitCode() == 127 && !strings.Contains(string(out), "Not authorized"):
		return ErrNoPrompt
	}
	if msg := lastLines(string(out), 6); msg != "" {
		return errors.New(msg)
	}
	return err
}

// InstallPackage is the root side; current is the version of this binary.
func InstallPackage(args []string, current string) error {
	if len(args) != 4 {
		return fmt.Errorf("usage: lumino %s <deb|rpm> <package> <%s> <%s>", InstallPackageFlag, sumsName, sigName)
	}
	kind := map[string]Kind{"deb": KindDeb, "rpm": KindRPM}[args[0]]
	if kind == KindManual {
		return fmt.Errorf("unknown package type %q", args[0])
	}
	// private to root until verified: the source may be a link to any file
	dir, err := os.MkdirTemp("", "lumino-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	sums, err := readSome(args[2], 1<<20)
	if err != nil {
		return err
	}
	sig, err := readSome(args[3], 4<<10)
	if err != nil {
		return err
	}
	want, err := verifySums(sums, sig)
	if err != nil {
		return err
	}
	name, version := signedPackage(kind, want)
	if name == "" {
		return errors.New("the release has no package for this system")
	}
	if !Newer(version, current) {
		return fmt.Errorf("version %s is not newer than the installed %s", version, current)
	}
	file := filepath.Join(dir, name)
	if err := copyVerified(args[1], file, want[name]); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil { // apt reads it as another user
		return err
	}
	has := func(c string) bool { _, err := exec.LookPath(c); return err == nil }
	switch {
	case kind == KindDeb:
		return runRoot("apt-get", "-o", "DPkg::Lock::Timeout=60", "install", "-y", file)
	case has("dnf"):
		return runRoot("dnf", "install", "-y", file)
	case has("zypper"):
		return runRoot("zypper", "--non-interactive", "install", "--allow-unsigned-rpm", file)
	}
	return runRoot("rpm", "-U", file)
}

// signedPackage finds this system's package in the signed list. The list says
// the version too, so an old release can't be passed off as a new one.
func signedPackage(k Kind, sums map[string]string) (name, version string) {
	for n := range sums {
		if m := packageRx.FindStringSubmatch(n); m != nil && assetName(k, m[1]) == n {
			return n, m[1]
		}
	}
	return "", ""
}

var packageRx = regexp.MustCompile(`^lumino[-_](\d+\.\d+\.\d+(?:-[0-9A-Za-z.]*[A-Za-z][0-9A-Za-z.]*)?)(?:-1)?[._](?:amd64|arm64|x86_64|aarch64)\.(?:deb|rpm)$`)

func readSome(name string, limit int64) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}

func copyVerified(src, dst, sum string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if err := copySum(out, in, sum, filepath.Base(dst), nil); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func lastLines(s string, n int) string {
	ll := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(ll[max(0, len(ll)-n):], "\n")
}
