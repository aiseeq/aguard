package prune

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Entry references in ticket and transcript text: "claude-tmp/<name>", "claude-tmp/glint-probes/<name>"
// and "claude-tmp/claude-1000/s/<name>". A name is a whole path component: it ends only at "/", at the end
// of the text, or at a character that cannot belong to a name written in a ticket (refHardStop).
// Where the name may also end earlier (trailing sentence punctuation or a closing bracket) every reading is
// kept, so an ambiguous reference protects each entry it may name. A reading that ends in "*" protects both
// the entry of that literal name and, as a wildcard, every entry at its level that starts with the rest:
// "glint-probes/*" names all of glint-probes.

const (
	refRoot             = "claude-tmp/"
	agentDataRefRoot    = "agent-data/"
	scratchpadRefPrefix = "claude-1000/s/"
	glintRefPrefix      = "glint-probes/"
)

// refQuoteClosers: an opening quote right before a path lets its components contain spaces up to the closing quote.
var refQuoteClosers = map[rune]rune{'"': '"', '\'': '\'', '`': '`', '«': '»', '“': '”', '„': '“'}

// refSoftTail: punctuation that may close a sentence, a bracket or markup after a name, or be part of the name.
const refSoftTail = ".,:;!?)]}*"

// refHardStop: whitespace and control characters, the quotes " ' ` « » “ ” „, angle brackets < >,
// backslash (a JSON escape in transcripts) and |. None of them is taken as part of a referenced name.
func refHardStop(r rune) bool {
	if unicode.IsSpace(r) || unicode.IsControl(r) {
		return true
	}
	switch r {
	case '"', '\'', '`', '«', '»', '“', '”', '„', '<', '>', '\\', '|':
		return true
	}
	return false
}

// outsideRefs returns every entry ID the text may reference, relative to claude-tmp: full paths through
// "claude-tmp/" and short paths that start at a directory of claude-tmp holding removable entries.
// The caller lowercases ticket text; transcript text is matched as is.
func outsideRefs(text string) []string {
	var ids []string
	for offset := 0; ; {
		at := strings.Index(text[offset:], refRoot)
		if at < 0 {
			break
		}
		at += offset
		start := at + len(refRoot)
		ids = append(ids, refsWithQuote(text, start, at)...)
		offset = start
	}
	for offset := 0; ; {
		at := strings.Index(text[offset:], agentDataRefRoot)
		if at < 0 {
			break
		}
		at += offset
		start := at + len(agentDataRefRoot)
		for _, id := range agentDataRefsAt(text, start, refQuoteBefore(text, at)) {
			ids = append(ids, "agent-data:"+id)
		}
		offset = start
	}
	for _, prefix := range []string{glintRefPrefix, scratchpadRefPrefix} {
		ids = append(ids, shortRefs(text, prefix)...)
	}
	return ids
}

// agentDataRefsAt returns the dated entry path (term/project/name), even when
// the text continues with a filename below that entry.
func agentDataRefsAt(text string, start int, closer rune) []string {
	pos := start
	parts := make([]string, 0, 2)
	for range 2 {
		variants, end := componentVariants(text, pos, closer)
		if len(variants) == 0 {
			return nil
		}
		if end >= len(text) || text[end] != '/' {
			return nil
		}
		parts = append(parts, variants[0])
		pos = end + 1
	}
	last, _ := componentVariants(text, pos, closer)
	if len(last) == 0 {
		return nil
	}
	prefix := strings.Join(parts, "/") + "/"
	ids := make([]string, 0, len(last))
	for _, v := range last {
		ids = append(ids, prefix+v)
	}
	return ids
}

// shortRefs reads "<top>/<entry>" written without "claude-tmp/" (decision of the master, return 6): prefix is
// "glint-probes/" or "claude-1000/s/", and left of it is the start of the text, whitespace, a quote, a bracket
// or "/". Only the nested entry, the one that could be removed, is returned, not the top directory itself.
func shortRefs(text, prefix string) []string {
	var ids []string
	for offset := 0; ; {
		at := strings.Index(text[offset:], prefix)
		if at < 0 {
			return ids
		}
		at += offset
		offset = at + len(prefix)
		if !refLeftBoundary(text, at) {
			continue
		}
		for _, id := range refsWithQuote(text, at, at) {
			if strings.HasPrefix(id, prefix) {
				ids = append(ids, id)
			}
		}
	}
}

// refLeftBoundary: a path component may start at index at.
func refLeftBoundary(text string, at int) bool {
	if at == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(text[:at])
	return refHardStop(r) || strings.ContainsRune("/([{", r)
}

// refsWithQuote reads the components at start unquoted and, when a quote opens the path token ending at
// tokenEnd, also up to its closing quote.
func refsWithQuote(text string, start, tokenEnd int) []string {
	ids := refsAt(text, start, 0)
	if closer := refQuoteBefore(text, tokenEnd); closer != 0 {
		ids = append(ids, refsAt(text, start, closer)...)
	}
	return ids
}

// refQuoteBefore finds the quote that opens the path token ending at "claude-tmp/" (0 when unquoted).
func refQuoteBefore(text string, at int) rune {
	for i := at; i > 0; {
		r, size := utf8.DecodeLastRuneInString(text[:i])
		if refHardStop(r) {
			return refQuoteClosers[r]
		}
		i -= size
	}
	return 0
}

// refsAt reads the components after "claude-tmp/" at start; closer is the closing quote in quoted mode.
func refsAt(text string, start int, closer rune) []string {
	first, end := componentVariants(text, start, closer)
	ids := append([]string(nil), first...)
	if end >= len(text) || text[end] != '/' {
		return ids
	}
	var prefix string
	rest := end + 1
	switch component := text[start:end]; {
	case component+"/" == glintRefPrefix:
		prefix = glintRefPrefix
	case component+"/s/" == scratchpadRefPrefix && strings.HasPrefix(text[rest:], "s/"):
		prefix, rest = scratchpadRefPrefix, rest+len("s/")
	default:
		return ids
	}
	children, _ := componentVariants(text, rest, closer)
	for _, child := range children {
		ids = append(ids, prefix+child)
	}
	return ids
}

// componentVariants reads one path component from start and returns its readings and the index where it ends.
func componentVariants(text string, start int, closer rune) ([]string, int) {
	end := start
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if r == '/' || r == '\\' || unicode.IsControl(r) || (closer == 0 && refHardStop(r)) || (closer != 0 && r == closer) {
			break
		}
		end += size
	}
	component := text[start:end]
	var variants []string
	for name := component; name != ""; name = name[:len(name)-1] {
		variants = append(variants, name)
		if !strings.ContainsRune(refSoftTail, rune(name[len(name)-1])) {
			break
		}
	}
	return variants, end
}
