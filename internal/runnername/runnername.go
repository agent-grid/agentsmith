// Package runnername holds the capability rules for new managed runners
// (SPEC.md §3.2, §3.5): names are <os>-<arch>-<n> from the machine's own
// platform, and the only label a new runner may add is the closed rule label
// as-<slug> (agentsmith is still accepted from old servers). Nothing here
// ever puts a host, machine or repository name into a runner name or label.
//
// It applies to runners being created. Runners already registered, and
// their saved records, are never checked against it: they keep their names
// and labels.
package runnername

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/scaler"
)

// MaxIndex bounds n in <os>-<arch>-<n>.
const MaxIndex = 9999

var (
	nameRE      = regexp.MustCompile(`^(linux|macos)-(x64|arm64)-([1-9][0-9]{0,3})$`)
	ruleLabelRE = regexp.MustCompile(`^as-[a-z0-9-]{1,32}$`)
	roleLabelRE = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
)

// Legacy is the label servers before capability runners added to every
// order. New agents still accept it, so mixed versions work; it stands in
// for the role on those orders.
const Legacy = "agentsmith"

// DefaultRole is the role a new runner gets when none is given, and the
// only role a machine accepts from orders unless its allowlist names others
// (SPEC.md §3.2). Every new managed runner carries exactly one role, so a
// suggested runs-on line is never bare defaults, which would also match a
// release runner of the same platform.
const DefaultRole = "ci"

// defaultLabels are GitHub's default runner labels, lower case: a role
// label may not repeat them.
var defaultLabels = map[string]bool{
	"self-hosted": true, "linux": true, "macos": true, "windows": true,
	"x64": true, "arm64": true, "arm": true,
}

// NoDefaultLabelsRefused is the answer to a join token that asks for such a
// runner: only the local command may leave out GitHub's default labels (SPEC.md
// §3.2).
const NoDefaultLabelsRefused = "a runner without GitHub's default labels (self-hosted, OS, architecture) can only be added on the machine itself, with `agentsmith runner add --no-default-labels`"

// GitHubLabel reports whether l is one of GitHub's default labels, in any case.
func GitHubLabel(l string) bool { return defaultLabels[strings.ToLower(l)] }

// OSLabel is GitHub's default label for a GOOS, "" for one it has none for.
func OSLabel(goos string) string {
	switch strings.ToLower(goos) {
	case "darwin":
		return "macOS"
	case "linux":
		return "Linux"
	case "windows":
		return "Windows"
	}
	return ""
}

// ArchLabel is GitHub's default label for a GOARCH, "" for one it has none for.
func ArchLabel(goarch string) string {
	switch strings.ToLower(goarch) {
	case "arm64":
		return "ARM64"
	case "amd64":
		return "X64"
	case "arm":
		return "ARM"
	}
	return ""
}

// GitHubLabels are the labels GitHub gives a runner on this platform unless
// it is registered without them.
func GitHubLabels(goos, goarch string) []string {
	out := []string{"self-hosted"}
	for _, l := range []string{OSLabel(goos), ArchLabel(goarch)} {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Release-lane words (SPEC.md §3.2), matched per '-'-separated part. Short
// words that start ordinary ones (sign → signal, prod → product, ship →
// shipyard) are matched only as whole tokens or fixed forms (roleTokens);
// unambiguous stems match the start of a part (roleStems: releases,
// deploying, notarize…) and some the end (roleSuffixes: prerelease,
// autodeploy). So ios-release, prod-ci, sign, signing and notarize are
// refused while signal-ci, product-ci and design-ci pass. A backstop only:
// each machine's allowlist names the roles it accepts.
var (
	roleTokens = []string{"sign", "signs", "signed", "signer", "signers", "signing", "prod", "prods", "production", "prd",
		"ship", "ships", "shipped", "shipping", "shipit", "promote", "promotes", "promoted", "promotion", "codesign"}
	// platformWords may follow a fixed word in one part: prodmac, shipios,
	// signmac are refused like prod-mac.
	platformWords = []string{"mac", "macos", "osx", "ios", "ipados", "tvos", "watchos", "linux", "win", "windows",
		"android", "arm", "arm64", "x64", "x86", "amd64"}
	roleStems    = []string{"release", "deploy", "publish", "upload", "notar", "codesign", "signing", "promot"}
	roleSuffixes = []string{"release", "deploy", "publish", "upload", "codesign"}
)

// releaseWord is the release-lane word in label, "" when none.
func releaseWord(label string) string {
	for _, part := range strings.Split(strings.ToLower(label), "-") {
		// Trailing digits don't hide a word: prod1, ship2, sign2.
		bare := strings.TrimRight(part, "0123456789")
		for _, w := range roleTokens {
			if bare == w || (strings.HasPrefix(bare, w) && slices.Contains(platformWords, bare[len(w):])) {
				return w
			}
		}
		for _, w := range roleStems {
			if strings.HasPrefix(part, w) {
				return w
			}
		}
		for _, w := range roleSuffixes {
			if strings.HasSuffix(part, w) {
				return w
			}
		}
	}
	return ""
}

// Prefix is "<os>-<arch>" for a Go GOOS/GOARCH pair, in GitHub's default
// label words, lower case: linux-x64, linux-arm64, macos-x64, macos-arm64.
func Prefix(goos, goarch string) (string, bool) {
	var os, arch string
	switch strings.ToLower(goos) {
	case "linux":
		os = "linux"
	case "darwin":
		os = "macos"
	default:
		return "", false
	}
	switch strings.ToLower(goarch) {
	case "amd64":
		arch = "x64"
	case "arm64":
		arch = "arm64"
	default:
		return "", false
	}
	return os + "-" + arch, true
}

// Name is prefix-n.
func Name(prefix string, n int) string { return prefix + "-" + strconv.Itoa(n) }

// Valid reports whether name is a capability name.
func Valid(name string) bool { return nameRE.MatchString(name) }

// Index is n when name (any case) is prefix-n.
func Index(prefix, name string) (int, bool) {
	m := nameRE.FindStringSubmatch(strings.ToLower(name))
	if m == nil || m[1]+"-"+m[2] != prefix {
		return 0, false
	}
	n, err := strconv.Atoi(m[3])
	return n, err == nil
}

// Next returns count free indexes for prefix, the smallest first, skipping
// every index a taken name (any case) already uses.
func Next(prefix string, taken []string, count int) ([]int, error) {
	used := map[int]bool{}
	for _, t := range taken {
		if n, ok := Index(prefix, t); ok {
			used[n] = true
		}
	}
	return NextFree(used, count)
}

// NextFree returns count indexes not in used, the smallest first, and marks
// them used.
func NextFree(used map[int]bool, count int) ([]int, error) {
	var out []int
	for n := 1; n <= MaxIndex && len(out) < count; n++ {
		if !used[n] {
			used[n] = true
			out = append(out, n)
		}
	}
	if len(out) < count {
		return nil, errors.New("no free runner index left")
	}
	return out, nil
}

// ValidIndexes reports whether idx holds count distinct indexes in range.
func ValidIndexes(idx []int, count int) bool {
	if len(idx) != count {
		return false
	}
	seen := map[int]bool{}
	for _, n := range idx {
		if n < 1 || n > MaxIndex || seen[n] {
			return false
		}
		seen[n] = true
	}
	return true
}

// Label reports whether a new runner may carry l on its own: a rule label
// as-<slug>, the legacy agentsmith, or a valid role label.
func Label(l string) bool { return l == Legacy || ruleLabelRE.MatchString(l) || RoleLabel(l) == nil }

// RoleLabel checks the one optional capability/role label a new runner may
// carry besides rule labels (e.g. size-m). It is validated, never free
// text: ^[a-z][a-z0-9-]{1,31}$, not a default label or stop-hold, containing none of
// release, sign, deploy or publish. The server also refuses machine and
// repo names and reserved runners' labels, which only it knows.
func RoleLabel(l string) error {
	low := strings.ToLower(l)
	switch {
	case !roleLabelRE.MatchString(l):
		return errors.New("a role label must be 2 to 32 characters: a lower-case letter, then lower-case letters, digits or '-'")
	case ruleLabelRE.MatchString(l) || l == Legacy:
		return errors.New("labels starting with as- and the label agentsmith are set by AgentSmith itself; pick a role label such as size-s")
	case low == scaler.StopHoldLabel:
		return fmt.Errorf("%q is what a runner gets while its machine is held before a stop; pick a role label such as size-s", l)
	case defaultLabels[low]:
		return fmt.Errorf("%q is one of GitHub's default labels, which every runner already has", l)
	}
	if w := releaseWord(low); w != "" {
		return fmt.Errorf("a role label may not use the word %q: release, signing, shipping, upload and deploy jobs never run on shared runners", w)
	}
	return nil
}

// ValidateLabels checks the labels a new runner adds to GitHub's defaults:
// any number of rule labels as-<slug> (at most 8 labels in all), the legacy
// agentsmith, and at most one role label.
func ValidateLabels(labels []string) error {
	if len(labels) > 8 {
		return errors.New("at most 8 runner labels")
	}
	roles, seen := 0, map[string]bool{}
	for _, l := range labels {
		if seen[l] {
			return fmt.Errorf("label %q is given twice", l)
		}
		seen[l] = true
		if l == Legacy || ruleLabelRE.MatchString(l) {
			continue
		}
		if err := RoleLabel(l); err != nil {
			return fmt.Errorf("label %q: %w", l, err)
		}
		if roles++; roles > 1 {
			return errors.New("exactly one role label besides as-<slug> rule labels")
		}
	}
	return nil
}

// Role is the role label among labels ("" when none): the one label that
// is neither a rule label nor the legacy agentsmith.
func Role(labels []string) string {
	for _, l := range labels {
		if l != Legacy && !ruleLabelRE.MatchString(l) {
			return l
		}
	}
	return ""
}

// WithRole returns labels with DefaultRole added when they carry no role
// and not the legacy agentsmith label (which older servers' runners use in
// its place).
func WithRole(labels []string) []string {
	if Role(labels) != "" || containsString(labels, Legacy) {
		return labels
	}
	return append(append([]string{}, labels...), DefaultRole)
}

// RolesFor is the roles a machine accepts from orders for repo: those its
// allowlist lists for the repo, else for its owner, else DefaultRole.
func RolesFor(roles map[string][]string, repo string) []string {
	repo = strings.ToLower(repo)
	owner, _, _ := strings.Cut(repo, "/")
	if r, ok := roles[repo]; ok && len(r) > 0 {
		return r
	}
	if r, ok := roles[owner]; ok && len(r) > 0 {
		return r
	}
	return []string{DefaultRole}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ReleaseLane is the release-lane word in a workflow, job or label name,
// "" when none: the same rule as for role labels, with the name split on
// anything that is not a letter or digit ("Release / build-linux",
// "deploy_prod", "Publish to npm").
//
// The name is split into words of letters, digits, format characters and
// combining marks, and each word is checked (security review, #205):
//   - a format character (zero-width space or joiner, soft hyphen…) or a
//     combining mark inside a word could hide a word, so the word counts as
//     a release lane ("hidden-char"), never split on;
//   - the word is folded: fullwidth forms, ligatures, accented Latin letters
//     (é → e) and Cyrillic, Greek and small-capital letters that look Latin
//     become ASCII, so "Café build" is plain ASCII;
//   - after folding, a word with no ASCII letter or digit ("non-ascii") or
//     one mixing ASCII letters with other letters ("mixed-script") counts
//     as a release lane: it can't be told apart from a disguise.
//
// The fold is explicit tables; no Unicode normalisation dependency.
func ReleaseLane(name string) string {
	word := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.M, r)
	}
	for _, part := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return !word(r) }) {
		if strings.ContainsFunc(part, func(r rune) bool { return unicode.Is(unicode.Cf, r) || unicode.Is(unicode.M, r) }) {
			return "hidden-char"
		}
		f := foldName(part)
		asciiLetter, asciiAny, other := false, false, false
		for _, r := range f {
			switch {
			case r < 0x80:
				asciiAny = true
				asciiLetter = asciiLetter || unicode.IsLetter(r)
			case unicode.IsLetter(r) || unicode.IsDigit(r):
				other = true
			}
		}
		if other && !asciiAny {
			return "non-ascii"
		}
		if other && asciiLetter {
			return "mixed-script"
		}
		if w := releaseWord(f); w != "" {
			return w
		}
	}
	return ""
}

// confusables are letters that look like ASCII ones (Cyrillic, Greek,
// Latin small capitals), folded to ASCII lower case.
var confusables = map[rune]rune{
	'а': 'a', 'в': 'b', 'е': 'e', 'ё': 'e', 'к': 'k', 'м': 'm', 'н': 'h', 'о': 'o', 'р': 'p', 'с': 'c', 'т': 't', 'у': 'y', 'х': 'x',
	'і': 'i', 'ї': 'i', 'ј': 'j', 'ѕ': 's', 'ԁ': 'd', 'ԛ': 'q', 'ԝ': 'w', 'һ': 'h', 'ɡ': 'g', 'ⅼ': 'l', 'ı': 'i',
	'α': 'a', 'β': 'b', 'ε': 'e', 'η': 'n', 'ι': 'i', 'κ': 'k', 'ν': 'v', 'ο': 'o', 'ρ': 'p', 'τ': 't', 'υ': 'u', 'χ': 'x', 'ω': 'w',
	'ᴀ': 'a', 'ʙ': 'b', 'ᴄ': 'c', 'ᴅ': 'd', 'ᴇ': 'e', 'ɢ': 'g', 'ʜ': 'h', 'ɪ': 'i', 'ᴊ': 'j', 'ᴋ': 'k', 'ʟ': 'l', 'ᴍ': 'm', 'ɴ': 'n',
	'ᴏ': 'o', 'ᴘ': 'p', 'ʀ': 'r', 'ꜱ': 's', 'ᴛ': 't', 'ᴜ': 'u', 'ᴠ': 'v', 'ᴡ': 'w', 'ʏ': 'y', 'ᴢ': 'z',
}

// accented maps accented Latin letters to their base letter.
var accented = func() map[rune]rune {
	m := map[rune]rune{}
	for base, list := range map[rune]string{
		'a': "àáâãäåāăąǎȁȃȧạảấầẩẫậắằẳẵặ", 'c': "çćĉċč", 'd': "ďđ", 'e': "èéêëēĕėęěȅȇẹẻẽếềểễệ", 'g': "ĝğġģǧ",
		'h': "ĥħ", 'i': "ìíîïĩīĭįǐȉȋịỉ", 'j': "ĵ", 'k': "ķǩ", 'l': "ĺļľŀł", 'n': "ñńņňǹ",
		'o': "òóôõöøōŏőǒȍȏọỏốồổỗộớờởỡợơ", 'r': "ŕŗřȑȓ", 's': "śŝşšș", 't': "ţťŧț", 'u': "ùúûüũūŭůűųǔȕȗụủứừửữựư",
		'w': "ŵẁẃẅ", 'y': "ýÿŷỳỵỷỹ", 'z': "źżž",
	} {
		for _, r := range list {
			m[r] = base
		}
	}
	return m
}()

var ligatures = map[rune]string{'ﬀ': "ff", 'ﬁ': "fi", 'ﬂ': "fl", 'ﬃ': "ffi", 'ﬄ': "ffl", 'ﬅ': "st", 'ﬆ': "st", 'ĳ': "ij", 'ß': "ss", 'æ': "ae", 'œ': "oe"}

// foldName lower-cases name and folds the look-alikes above to ASCII.
func foldName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 0xFF01 && r <= 0xFF5E: // fullwidth ASCII
			b.WriteRune(unicode.ToLower(r - 0xFEE0))
		case ligatures[r] != "":
			b.WriteString(ligatures[r])
		case accented[r] != 0:
			b.WriteRune(accented[r])
		case confusables[r] != 0:
			b.WriteRune(confusables[r])
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
