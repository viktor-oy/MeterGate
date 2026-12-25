// docs-check fails when a relative link or #anchor in the repo's Markdown points nowhere.
// Targets must be files git would ship (tracked, or new and not ignored), so a link to a
// gitignored file that only exists locally is caught too. External links aren't fetched.
package main

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"unicode"
)

var (
	fence      = regexp.MustCompile("^ {0,3}(```|~~~)")
	heading    = regexp.MustCompile(`^ {0,3}#{1,6}\s+(.*?)(\s+#+)?\s*$`)
	codeSpan   = regexp.MustCompile("`+[^`]*`+")
	inlineLink = regexp.MustCompile(`\[[^\]]*\]\(\s*<?([^)\s>]+)>?(\s+[^)]*)?\)`)
	refLink    = regexp.MustCompile(`^ {0,3}\[[^\]]+\]:\s*<?([^\s>]+)`)
	linkText   = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	scheme     = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9+.-]*:|//)`)
)

type link struct {
	line   int
	target string
}

type doc struct {
	links   []link
	anchors map[string]bool
}

func main() {
	root := flag.String("root", ".", "repository root")
	flag.Parse()

	files, err := repoFiles(*root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "docs-check:", err)
		os.Exit(2)
	}
	problems, checked, err := check(*root, files)
	if err != nil {
		fmt.Fprintln(os.Stderr, "docs-check:", err)
		os.Exit(2)
	}
	for _, p := range problems {
		fmt.Println(p)
	}
	if len(problems) > 0 {
		fmt.Printf("docs-check: %d broken link(s) in %d Markdown files\n", len(problems), checked)
		os.Exit(1)
	}
	fmt.Printf("docs-check: links OK in %d Markdown files\n", checked)
}

// repoFiles lists the files git would ship: tracked plus untracked-but-not-ignored, minus deleted ones.
func repoFiles(root string) ([]string, error) {
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f == "" {
			continue
		}
		if _, err := os.Stat(path.Join(root, f)); err == nil {
			files = append(files, f)
		}
	}
	return files, nil
}

// check resolves every link in the .md files among files (slash paths relative to root).
func check(root string, files []string) (problems []string, checked int, err error) {
	known := map[string]bool{}
	for _, f := range files {
		known[f] = true
		for d := path.Dir(f); d != "."; d = path.Dir(d) {
			known[d+"/"] = true
		}
	}
	docs := map[string]doc{}
	load := func(f string) (doc, error) {
		if d, ok := docs[f]; ok {
			return d, nil
		}
		src, err := os.ReadFile(path.Join(root, f))
		if err != nil {
			return doc{}, err
		}
		docs[f] = parse(src)
		return docs[f], nil
	}

	for _, f := range files {
		if !strings.HasSuffix(f, ".md") {
			continue
		}
		d, err := load(f)
		if err != nil {
			return nil, 0, err
		}
		checked++
		for _, l := range d.links {
			msg, err := resolve(f, l.target, known, load)
			if err != nil {
				return nil, 0, err
			}
			if msg != "" {
				problems = append(problems, fmt.Sprintf("%s:%d: %s: %s", f, l.line, l.target, msg))
			}
		}
	}
	return problems, checked, nil
}

func resolve(from, target string, known map[string]bool, load func(string) (doc, error)) (string, error) {
	if scheme.MatchString(target) {
		return "", nil
	}
	p, frag, _ := strings.Cut(target, "#")
	p, _, _ = strings.Cut(p, "?")
	p, err := url.PathUnescape(p)
	if err != nil {
		return "bad escape", nil
	}
	if frag, err = url.PathUnescape(frag); err != nil {
		return "bad escape", nil
	}

	dest := from
	if p != "" {
		if strings.HasPrefix(p, "/") {
			dest = path.Clean(strings.TrimPrefix(p, "/"))
		} else {
			dest = path.Join(path.Dir(from), p)
		}
		if dest == ".." || strings.HasPrefix(dest, "../") {
			return "outside the repository", nil
		}
		if !known[dest] && !known[dest+"/"] && dest != "." {
			return "no such file in the repo (missing, or ignored by git)", nil
		}
	}

	if frag == "" || known[dest+"/"] {
		return "", nil
	}
	if !strings.HasSuffix(dest, ".md") {
		return "", nil // anchors in other files (#L42 in code) aren't checked
	}
	d, err := load(dest)
	if err != nil {
		return "", err
	}
	if !d.anchors[frag] {
		return "no heading for #" + frag, nil
	}
	return "", nil
}

// parse collects links and heading anchors, skipping fenced code and inline code.
func parse(src []byte) doc {
	d := doc{anchors: map[string]bool{}}
	seen := map[string]int{}
	open := ""
	sc := bufio.NewScanner(bytes.NewReader(src))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if m := fence.FindStringSubmatch(line); m != nil {
			if open == "" {
				open = m[1]
			} else if m[1] == open {
				open = ""
			}
			continue
		}
		if open != "" {
			continue
		}
		if m := heading.FindStringSubmatch(line); m != nil {
			s := slug(m[1])
			if c := seen[s]; c > 0 {
				d.anchors[fmt.Sprintf("%s-%d", s, c)] = true
			} else {
				d.anchors[s] = true
			}
			seen[s]++
		}
		text := codeSpan.ReplaceAllString(line, "")
		for _, m := range inlineLink.FindAllStringSubmatch(text, -1) {
			d.links = append(d.links, link{n, m[1]})
		}
		if m := refLink.FindStringSubmatch(text); m != nil {
			d.links = append(d.links, link{n, m[1]})
		}
	}
	return d
}

// slug is GitHub's heading anchor: lower case, spaces to hyphens, punctuation dropped.
func slug(h string) string {
	h = linkText.ReplaceAllString(h, "$1")
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Mn, r):
			b.WriteRune(r)
		}
	}
	return b.String()
}
