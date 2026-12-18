package osvscanner

import (
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/gobwas/glob"
	"github.com/google/osv-scanner/v2/internal/cachedregexp"
	"github.com/google/osv-scanner/v2/internal/cmdlogger"
)

// excludePatterns holds parsed patterns for excluding paths during scanning.
// Supports three types of patterns:
//   - dirsToSkip: exact directory names to skip
//   - globPattern: glob patterns (g:pattern syntax)
//   - regexPattern: regex patterns (r:pattern syntax)
type excludePatterns struct {
	dirsToSkip   []string       // Exact directory names to skip
	globPattern  *glob.Pattern  // Combined glob pattern using {p1,p2,...} syntax
	regexPattern *regexp.Regexp // Combined regex pattern using (?:p1)|(?:p2)|... syntax
}

// parseExcludePatterns parses the exclude patterns from command line.
// Pattern syntax (matching --lockfile flag style):
//   - "dirname" or ":dirname" -> exact directory name (dirsToSkip)
//   - "g:pattern" -> glob pattern (globPattern)
//   - "r:pattern" -> regex pattern (regexPattern)
//
// The ":" prefix is an escape hatch for directory names containing colons.
func parseExcludePatterns(patterns []string) (*excludePatterns, error) {
	var dirsToSkip []string
	var globPatterns []string
	var regexPatterns []string

	for _, p := range patterns {
		patternType, pattern := parseExcludeArg(p)

		switch patternType {
		case "":
			// Exact directory name
			dirsToSkip = append(dirsToSkip, pattern)
		case "g":
			globPatterns = append(globPatterns, pattern)
		case "r":
			regexPatterns = append(regexPatterns, pattern)
		default:
			return nil, fmt.Errorf("unknown pattern type %q in %q; use g: for glob or r: for regex", patternType, p)
		}
	}

	result := &excludePatterns{
		dirsToSkip: dirsToSkip,
	}

	// Validate and compile glob patterns using {p1,p2,...} syntax.
	if len(globPatterns) == 1 {
		g, err := glob.Compile(globPatterns[0], '/')
		if err != nil {
			return nil, fmt.Errorf("invalid glob pattern %q: %w", globPatterns[0], err)
		}
		result.globPattern = g
	} else if len(globPatterns) > 1 {
		escaped := make([]string, len(globPatterns))
		for i, pattern := range globPatterns {
			if _, err := glob.Compile(pattern, '/'); err != nil {
				return nil, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
			}
			escaped[i] = escapeGlobForBraceList(pattern)
		}
		combined := "{" + strings.Join(escaped, ",") + "}"
		g, err := glob.Compile(combined, '/')
		if err != nil {
			return nil, fmt.Errorf("invalid glob pattern %q: %w", combined, err)
		}
		result.globPattern = g
	}

	// Validate and compile regex patterns using (?:p1)|(?:p2)|... syntax.
	if len(regexPatterns) == 1 {
		r, err := cachedregexp.Compile(regexPatterns[0])
		if err != nil {
			return nil, fmt.Errorf("invalid regex pattern %q: %w", regexPatterns[0], err)
		}
		result.regexPattern = r
	} else if len(regexPatterns) > 1 {
		wrapped := make([]string, len(regexPatterns))
		for i, pattern := range regexPatterns {
			if _, err := cachedregexp.Compile(pattern); err != nil {
				return nil, fmt.Errorf("invalid regex pattern %q: %w", pattern, err)
			}
			wrapped[i] = "(?:" + pattern + ")"
		}
		combined := strings.Join(wrapped, "|")
		r, err := cachedregexp.Compile(combined)
		if err != nil {
			return nil, fmt.Errorf("invalid regex pattern %q: %w", combined, err)
		}
		result.regexPattern = r
	}

	return result, nil
}

// escapeGlobForBraceList escapes top-level literal commas and closing braces so
// a validated glob pattern keeps its standalone semantics inside `{p1,p2,...}`.
func escapeGlobForBraceList(pattern string) string {
	runes := []rune(pattern)
	var b strings.Builder
	b.Grow(len(pattern))

	braceDepth := 0
	for i := 0; i < len(runes); i++ {
		r := runes[i]

		if r == '\\' {
			b.WriteRune(r)
			if i+1 < len(runes) {
				i++
				b.WriteRune(runes[i])
			}

			continue
		}

		// Copy character classes verbatim so commas/braces inside [...] stay
		// unescaped and range syntax such as [A-]] is preserved.
		if r == '[' {
			b.WriteRune(r)
			i++
			if i < len(runes) && runes[i] == '!' {
				b.WriteRune(runes[i])
				i++
			}
			if i+2 < len(runes) && runes[i+1] == '-' {
				b.WriteRune(runes[i])
				b.WriteRune(runes[i+1])
				b.WriteRune(runes[i+2])
				i += 3
				if i < len(runes) {
					b.WriteRune(runes[i])
				}

				continue
			}
			for i < len(runes) {
				cr := runes[i]
				b.WriteRune(cr)
				if cr == '\\' && i+1 < len(runes) {
					i++
					b.WriteRune(runes[i])
				} else if cr == ']' {
					break
				}
				i++
			}

			continue
		}

		switch r {
		case '{':
			braceDepth++
			b.WriteRune(r)
		case '}':
			if braceDepth > 0 {
				braceDepth--
				b.WriteRune(r)
			} else {
				b.WriteString(`\}`)
			}
		case ',':
			if braceDepth > 0 {
				b.WriteRune(r)
			} else {
				b.WriteString(`\,`)
			}
		default:
			b.WriteRune(r)
		}
	}

	return b.String()
}

// parseExcludeArg parses a single exclude argument.
// Returns (patternType, pattern) where:
//   - patternType is "" for exact match, "g" for glob, "r" for regex, or the unknown prefix
//   - pattern is the actual pattern to use
//
// Unknown prefixes are returned as-is so the caller can provide appropriate error messages.
func parseExcludeArg(arg string) (string, string) {
	// Handle Windows absolute paths (e.g., C:\path)
	if runtime.GOOS == "windows" {
		if strings.HasPrefix(arg, "r:") || strings.HasPrefix(arg, "g:") {
			cmdlogger.Warnf("interpreting as regex/glob and not absolute path: %s", arg)
		} else if filepath.IsAbs(arg) {
			return "", arg
		}
	}

	patternType, pattern, found := strings.Cut(arg, ":")
	if !found {
		// No colon found, treat as exact directory name
		return "", arg
	}

	// Empty prefix means exact match (escape hatch for paths with colons)
	// "g" prefix means glob pattern
	// "r" prefix means regex pattern
	// Return all prefixes (including unknown ones) to let the caller handle validation
	return patternType, pattern
}
