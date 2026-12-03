package machineconfig

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v4"
)

const (
	// maxValidationProblems bounds the problems one error reports, so a
	// condition message names the first few rather than being cut mid-way.
	maxValidationProblems = 5
	// minValueWord is the shortest fragment of a configuration value that a
	// message may not contain. Shorter fragments, such as "1" or "on", occur
	// in the validators' own wording and carry nothing worth hiding.
	minValueWord = 3
	// minValueSubstring is the shortest value fragment also searched for
	// inside longer words, which catches a value glued to other text.
	minValueSubstring = 8
)

// docID is the prefix Talos puts before a document's errors: the document
// kind, "v1alpha1.Config", or a kind and a name such as "UserVolumeConfig/data".
var docID = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.]*(/.*)?$`)

// validationProblems reduces a Talos validation error to one line per problem,
// each naming the document kind and, where Talos's message is safe to show,
// the field path and the rule it breaks. Talos messages are free text that
// often quote the rejected value, and after resolution a value can be a
// secret, so a message is shown only with its quoted spans removed and only
// when it contains no fragment of any value in docs. Otherwise the problem is
// reported by document kind alone. hidden reports whether any value or
// message was left out.
func validationProblems(err error, docs []*yaml.Node) (problems []string, hidden bool) {
	values := valueWords(docs)
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			problems = append(problems, p)
		}
	}
	for _, e := range flattenList(err) {
		kind, leaves := documentLeaves(e)
		for _, leaf := range leaves {
			msg, ok, dropped := safeMessage(leaf, values)
			hidden = hidden || dropped || !ok
			switch {
			case ok && kind != "":
				add(kind + ": " + msg)
			case ok:
				add(msg)
			case kind != "":
				add(kind + ": a field fails validation; the message quotes a configuration value and is withheld")
			default:
				add("a check across documents fails; the message quotes a configuration value and is withheld")
			}
		}
	}
	if len(problems) > maxValidationProblems {
		more := len(problems) - maxValidationProblems
		problems = append(problems[:maxValidationProblems], "and "+strconv.Itoa(more)+" more")
	}
	return problems, hidden
}

// documentLeaves splits off the document prefix the Talos container puts on
// each document's error and returns the document kind, without the name a
// named document carries, and the problems under it. An error without such a
// prefix, such as a check across documents, has no kind.
func documentLeaves(err error) (string, []string) {
	inner := errors.Unwrap(err)
	if inner != nil {
		outer, in := err.Error(), inner.Error()
		if prefix, ok := strings.CutSuffix(outer, ": "+in); ok && docID.MatchString(prefix) {
			kind, _, _ := strings.Cut(prefix, "/")
			return kind, leaves(inner)
		}
	}
	return "", leaves(err)
}

// leaves returns the message of every single error in err, keeping the
// prefix of an error that wraps a list on each of its members.
func leaves(err error) []string {
	if list := listOf(err); list != nil {
		var out []string
		for _, e := range list {
			out = append(out, leaves(e)...)
		}
		return out
	}
	if inner := errors.Unwrap(err); inner != nil && listOf(inner) != nil {
		if prefix, ok := strings.CutSuffix(err.Error(), inner.Error()); ok {
			var out []string
			for _, l := range leaves(inner) {
				out = append(out, prefix+l)
			}
			return out
		}
	}
	return []string{err.Error()}
}

// flattenList returns the members of a top-level error list, or err itself.
func flattenList(err error) []error {
	if list := listOf(err); list != nil {
		var out []error
		for _, e := range list {
			out = append(out, flattenList(e)...)
		}
		return out
	}
	return []error{err}
}

// listOf returns the members of a hashicorp multierror or an errors.Join, or nil.
func listOf(err error) []error {
	switch e := err.(type) { //nolint:errorlint // only the error itself, not its chain, is a list here
	case interface{ WrappedErrors() []error }:
		return nonNil(e.WrappedErrors())
	case interface{ Unwrap() []error }:
		return nonNil(e.Unwrap())
	}
	return nil
}

func nonNil(errs []error) []error {
	out := make([]error, 0, len(errs))
	for _, e := range errs {
		if e != nil {
			out = append(out, e)
		}
	}
	return out
}

// safeMessage returns the first line of msg with quoted spans replaced, or
// false when what remains still contains a fragment of a value. dropped
// reports whether a quoted span was replaced.
func safeMessage(msg string, values map[string]bool) (line string, ok, dropped bool) {
	first, _, _ := strings.Cut(msg, "\n")
	line = strings.TrimSpace(dropQuoted(first))
	dropped = line != strings.TrimSpace(first)
	if line == "" {
		return "", false, dropped
	}
	for _, w := range words(line) {
		if values[w] {
			return "", false, dropped
		}
		for v := range values {
			if len(v) >= minValueSubstring && strings.Contains(w, v) {
				return "", false, dropped
			}
		}
	}
	return line, true, dropped
}

// dropQuoted replaces every span in double quotes or backticks with "...".
// Go's %q escapes quotes with a backslash, so an escaped quote does not end
// a double-quoted span. An unterminated span runs to the end.
func dropQuoted(s string) string {
	var b strings.Builder
	var quote rune
	escaped := false
	for _, r := range s {
		switch {
		case quote == '"' && escaped:
			escaped = false
		case quote == '"' && r == '\\':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
				b.WriteRune(r)
			}
		case r == '"' || r == '`':
			quote = r
			b.WriteRune(r)
			b.WriteString("...")
		default:
			b.WriteRune(r)
		}
	}
	if quote != 0 {
		b.WriteRune(quote)
	}
	return b.String()
}

// valueWords returns every word of every scalar value in docs, and each
// whole value, that is long enough to matter.
func valueWords(docs []*yaml.Node) map[string]bool {
	out := map[string]bool{}
	addWord := func(w string) {
		if len(w) >= minValueWord {
			out[w] = true
		}
	}
	for _, doc := range docs {
		_ = walkScalars(doc, func(n *yaml.Node) error {
			v := strings.TrimSpace(n.Value)
			if !strings.ContainsAny(v, "\n") {
				addWord(v)
			}
			for _, w := range words(v) {
				addWord(w)
			}
			return nil
		})
	}
	return out
}

// words splits s at white space and at punctuation that cannot be part of a
// path, an address or an encoded value, and trims trailing sentence marks.
func words(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(`,;()[]{}<>'"`+"`", r)
	})
	out := fields[:0]
	for _, f := range fields {
		f = strings.TrimRight(f, ".:!?")
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}
