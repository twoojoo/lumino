package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/twoojoo/lumino/internal/db"
)

// Redaction keeps credentials out of what is sent to the model.

const redacted = "<redacted>"

var sensitiveName = regexp.MustCompile(`(?i)(passw(or)?d|passphrase|(^|[_.:/-])pass($|[_.:/-])|requirepass|(^|_)pwd($|_)|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|ssh[_-]?key|credential|(^|[_.:/-])auth($|[_.:/-])|authorization|bearer|nkey|(^|[_.:/-])(jwt|creds|seed)($|[_.:/-])|(master|primary)auth|auth[_-]?(code|key|token)|cookie|session[_-]?(key|token|data)|signature|(^|_)dsn($|_)|connection[_-]?string|(^|_)pem($|_)|(^|_)salt($|_)|(^|_)(otp|totp|mfa)(_|$))`)

var textRules = []struct {
	rx   *regexp.Regexp
	repl string
}{
	// PEM private keys
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), "-----BEGIN PRIVATE KEY-----" + redacted + "-----END PRIVATE KEY-----"},
	// truncated PEM keys (no END marker)
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[A-Za-z0-9+/=\s]*`), "-----BEGIN PRIVATE KEY-----" + redacted},
	// PASSWORD 'x' / IDENTIFIED BY 'x' in DDL
	{regexp.MustCompile(`(?i)\b(password|identified\s+by)(\s+)'(?:[^']|'')*'`), "${1}${2}'" + redacted + "'"},
	// quoted values of sensitive names, spaces included
	{regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:password|passwd|passphrase|pwd|secret|token|credential|nkey|api[_-]?key|access[_-]?key)[a-z0-9_.-]*["']?\s*[:=]\s*)("(?:[^"\\\n]|\\.)+"|'(?:[^'\\\n]|\\.)+')`), `${1}"` + redacted + `"`},
	// "password: several words" in plain text, up to the end of the line
	{regexp.MustCompile(`(?im)\b((?:password|passwd|passphrase|pwd|nkey)[ \t]*:[ \t]+)([^\s"',;&}<][^"',;&}\n]{2,})`), "${1}" + redacted},
	// Authorization headers
	{regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*["']?(bearer|basic|token)\s+)[^\s"',]+`), "${1}" + redacted},
	// key=value / key: value with sensitive keys
	{regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|client[_-]?secret)[a-z0-9_.-]*)(["']?\s*[:=]\s*["']?)([^\s"',;&}]{3,})`), "${1}${2}" + redacted},
	// credentials embedded in URLs: scheme://user:pass@host
	{regexp.MustCompile(`([a-z][a-z0-9+.-]*://[^\s:/@]+:)[^\s@/]+@`), "${1}" + redacted + "@"},
	// JWTs
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), redacted},
	// NKey seeds (NATS), alone or in a .creds file
	{regexp.MustCompile(`\bS[ACNOUX][A-Z2-7]{56}\b`), redacted},
	// AWS access keys, GitHub/GitLab/Slack/OpenAI/Anthropic style tokens
	{regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`), redacted},
	{regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{20,}|glpat-[A-Za-z0-9_-]{20,}|xox[abpr]-[A-Za-z0-9-]{10,}|sk-[A-Za-z0-9_-]{20,})\b`), redacted},
}

// RedactText scrubs credentials from free text (logs, describe output).
func RedactText(s string) string {
	for _, r := range textRules {
		s = r.rx.ReplaceAllString(s, r.repl)
	}
	return s
}

// redactStatement is a statement for the model: the arguments of a command
// language can be JSON documents.
func redactStatement(lang db.Language, s string) string {
	if l, ok := lang.(db.ArgLanguage); ok {
		if args, err := l.Args(s); err == nil {
			changed := false
			for i, a := range args {
				if r, ok := redactJSON(a); ok {
					args[i], changed = r, true
				}
			}
			if changed {
				s = l.Join(args)
			}
		}
	}
	return RedactText(s)
}

// redactCell is a value of a result for the model: credentials inside JSON
// documents are found by the names of their fields, at any depth, and
// binary data is only told by its size (it can be anything, compressed).
func redactCell(v any, k db.Kind) string {
	switch x := v.(type) {
	case []byte:
		if len(x) > 16 && (!utf8.Valid(x) || bytes.IndexByte(x, 0) >= 0) {
			return fmt.Sprintf("<%d bytes of binary data>", len(x))
		}
		if utf8.Valid(x) {
			if s, ok := redactJSON(string(x)); ok {
				v = s
			}
		}
	case string:
		if s, ok := redactJSON(x); ok {
			v = s
		}
	}
	return RedactText(db.CellText(v, k))
}

// redactJSON redacts a JSON document; ok is false when there is nothing to
// change in it (or s isn't JSON).
func redactJSON(s string) (string, bool) {
	t := strings.TrimSpace(s)
	if t == "" || t[0] != '{' && t[0] != '[' {
		return s, false
	}
	d := json.NewDecoder(strings.NewReader(t))
	d.UseNumber()
	var out bytes.Buffer
	changed := false
	for d.More() { // one document per line, too
		var v any
		if d.Decode(&v) != nil {
			return s, false
		}
		v, c := redactValue(v, 0)
		changed = changed || c
		e := json.NewEncoder(&out)
		e.SetEscapeHTML(false)
		if e.Encode(v) != nil {
			return s, false
		}
	}
	return strings.TrimSpace(out.String()), changed
}

func redactValue(v any, depth int) (any, bool) {
	if depth > 100 {
		return redacted, true
	}
	changed := false
	switch x := v.(type) {
	case map[string]any:
		// {"name": "password", "value": "…"}
		pair := false
		for k, e := range x {
			if n, ok := e.(string); ok && SensitiveColumn(n) {
				switch strings.ToLower(k) {
				case "name", "key", "field", "header":
					pair = true
				}
			}
		}
		for k, e := range x {
			hide := SensitiveColumn(k)
			switch strings.ToLower(k) {
			case "value", "values", "val", "data":
				hide = hide || pair
			}
			if hide && e != nil {
				x[k], changed = redacted, true
				continue
			}
			var c bool
			if x[k], c = redactValue(e, depth+1); c {
				changed = true
			}
		}
	case []any:
		for i, e := range x {
			var c bool
			if x[i], c = redactValue(e, depth+1); c {
				changed = true
			}
		}
	case string:
		if s, ok := redactJSON(x); ok { // a document inside a string
			return s, true
		}
		if s := RedactText(x); s != x {
			return s, true
		}
	}
	return v, changed
}

// SensitiveColumn reports whether a column name looks like it holds
// credentials (its values are redacted in samples sent to the model).
func SensitiveColumn(name string) bool { return sensitiveName.MatchString(name) }
