package app

import (
	"regexp"
	"strings"
)

var (
	mdFenceRe       = regexp.MustCompile("^\\s*(?:```|~~~).*$")
	mdHeadingRe     = regexp.MustCompile(`^(\s*)#{1,6}\s+(.*)$`)
	mdBlockquoteRe  = regexp.MustCompile(`^(\s*)(?:>\s*)+`)
	mdHRuleRe       = regexp.MustCompile(`^\s*(?:[-*_]\s*){3,}$`)
	mdUnorderedRe   = regexp.MustCompile(`^(\s*)[*+]\s+(.*)$`)
	mdOrderedRe     = regexp.MustCompile(`^(\s*\d+\.)\s+(.*)$`)
	mdTableSepRe    = regexp.MustCompile(`^\s*\|?(?:\s*:?-{2,}:?\s*\|)+\s*:?-{2,}:?\s*\|?\s*$`)
	mdImageRe       = regexp.MustCompile(`!\[([^\]]*)\]\(([^)]+)\)`)
	mdLinkRe        = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	protectedSpan   = regexp.MustCompile("`[^`]+`|https?://[^\\s)]+")
	mdBoldItalicRe  = regexp.MustCompile(`\*\*\*(.+?)\*\*\*`)
	mdBoldStarRe    = regexp.MustCompile(`\*\*(.+?)\*\*`)
	mdBoldUnderRe   = regexp.MustCompile(`__(.+?)__`)
	mdStrikeRe      = regexp.MustCompile(`~~(.+?)~~`)
	mdItalicStarRe  = regexp.MustCompile(`\*([^*\n]+?)\*`)
	mdItalicUnderRe = regexp.MustCompile(`(^|[\s(（【])_([^_\n]+?)_([\s).,，。！？；：）】]|$)`)
	mdMultiBlankRe  = regexp.MustCompile(`\n{3,}`)
)

// CleanMarkdown strips Markdown formatting for plain-text IM display (e.g. QQ),
// preserving ordered list markers (1., 2., 3.) and unordered list markers (- ).
func CleanMarkdown(text string) string {
	if strings.TrimSpace(text) == "" {
		return text
	}

	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	out := make([]string, 0, len(lines))

	inCodeBlock := false
	for _, line := range lines {
		if mdFenceRe.MatchString(line) {
			inCodeBlock = !inCodeBlock
			continue
		}
		if inCodeBlock {
			out = append(out, line)
			continue
		}

		if mdTableSepRe.MatchString(line) {
			continue
		}

		// Preserve ordered list ("1. ") and "- " unordered list; normalize "* " / "+ " to "- ".
		var listPrefix string
		body := line
		if m := mdOrderedRe.FindStringSubmatch(line); len(m) == 3 {
			listPrefix = m[1] + " "
			body = m[2]
		} else if strings.HasPrefix(strings.TrimLeft(line, " \t"), "- ") && !mdHRuleRe.MatchString(line) {
			trimmed := strings.TrimLeft(line, " \t")
			indent := line[:len(line)-len(trimmed)]
			listPrefix = indent + "- "
			body = trimmed[2:]
		} else if m := mdUnorderedRe.FindStringSubmatch(line); len(m) == 3 {
			listPrefix = m[1] + "- "
			body = m[2]
		} else {
			if mdHRuleRe.MatchString(line) {
				out = append(out, "")
				continue
			}
			body = mdBlockquoteRe.ReplaceAllString(body, "$1")
			if m := mdHeadingRe.FindStringSubmatch(body); len(m) == 3 {
				body = m[1] + m[2]
			}
		}

		// Clean table row outer pipes if line looks like "| a | b |".
		trimmedBody := strings.TrimSpace(body)
		if strings.HasPrefix(trimmedBody, "|") && strings.HasSuffix(trimmedBody, "|") && len(trimmedBody) >= 2 {
			inner := strings.Trim(trimmedBody, "|")
			parts := strings.Split(inner, "|")
			for i := range parts {
				parts[i] = strings.TrimSpace(parts[i])
			}
			body = strings.Join(parts, " | ")
		}

		body = cleanInlineMarkdown(body)
		out = append(out, listPrefix+body)
	}

	joined := strings.Join(out, "\n")
	joined = mdMultiBlankRe.ReplaceAllString(joined, "\n\n")
	return strings.TrimSpace(joined)
}

func cleanInlineMarkdown(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = mdImageRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := mdImageRe.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		alt := strings.TrimSpace(sub[1])
		url := strings.TrimSpace(sub[2])
		if alt != "" {
			return alt + " (" + url + ")"
		}
		return url
	})
	s = mdLinkRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := mdLinkRe.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		label := strings.TrimSpace(sub[1])
		url := strings.TrimSpace(sub[2])
		if label == "" || label == url {
			return url
		}
		return label + " (" + url + ")"
	})
	var protected []string
	s = protectedSpan.ReplaceAllStringFunc(s, func(value string) string {
		protected = append(protected, strings.Trim(value, "`"))
		return "\x00"
	})
	s = mdBoldItalicRe.ReplaceAllString(s, "$1")
	s = mdBoldStarRe.ReplaceAllString(s, "$1")
	s = mdBoldUnderRe.ReplaceAllString(s, "$1")
	s = mdStrikeRe.ReplaceAllString(s, "$1")
	s = mdItalicStarRe.ReplaceAllString(s, "$1")
	s = mdItalicUnderRe.ReplaceAllString(s, "$1$2$3")
	var out strings.Builder
	for _, value := range protected {
		before, after, _ := strings.Cut(s, "\x00")
		out.WriteString(before)
		out.WriteString(value)
		s = after
	}
	return out.String() + s
}
