// Command betula-links drafts a link post from the newest Betula bookmarks
// carrying a given tag. Run it from the root of the blog repository.
//
// Betula has no JSON API and its RSS feed only covers five days (without
// bookmark ids), so this reads the public, paginated /tag/<name> page instead.
//
// Environment: BETULA_URL, BETULA_TAG. When a post is written, its path and link
// count are appended to $GITHUB_OUTPUT.
package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/PuerkitoBio/goquery"
)

const (
	minLinks  = 5
	statePath = "data/betula.json"
	postsDir  = "content/posts"
)

type state struct {
	LastID int `json:"last_id"`
}

type bookmark struct {
	ID                      int
	URL, Title, Description string
}

var (
	client = &http.Client{Timeout: 30 * time.Second}

	titleEscaper = strings.NewReplacer(
		`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`,
		"[", `\[`, "]", `\]`, "<", `\<`, ">", `\>`,
	)
	urlEscaper = strings.NewReplacer(
		" ", "%20", "<", "%3C", ">", "%3E", `\`, "%5C", "{", "%7B", "}", "%7D",
	)

	escapedBullet = regexp.MustCompile(`(?m)^\\- `)
)

func main() {
	log.SetFlags(0)
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	baseURL, tag := os.Getenv("BETULA_URL"), os.Getenv("BETULA_TAG")
	if baseURL == "" || tag == "" {
		return errors.New("BETULA_URL and BETULA_TAG must be set")
	}

	last, err := readState()
	if err != nil {
		return err
	}
	bookmarks, err := fetchNew(baseURL, tag, last)
	if err != nil {
		return err
	}
	if last == nil {
		log.Printf("First run: %d bookmark(s)", len(bookmarks))
	} else {
		log.Printf("%d new bookmark(s) since id %d", len(bookmarks), last.LastID)
	}
	if len(bookmarks) < minLinks {
		return nil
	}

	now := time.Now().UTC()
	post := filepath.Join(postsDir, now.Format(time.DateOnly)+"-links.md")
	if err := writeNew(post, render(bookmarks, now)); err != nil {
		return err
	}
	if err := writeState(state{LastID: bookmarks[0].ID}); err != nil {
		return err
	}
	log.Printf("Wrote %s", post)
	return writeOutput(post, len(bookmarks))
}

// readState returns nil if there is no state yet, i.e. on the first run.
func readState() (*state, error) {
	data, err := os.ReadFile(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s state
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", statePath, err)
	}
	if s.LastID <= 0 {
		return nil, fmt.Errorf("%s: missing or invalid last_id", statePath)
	}
	return &s, nil
}

func writeState(s state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(statePath, append(data, '\n'), 0o644)
}

// writeNew creates path, failing rather than overwriting an existing post.
func writeNew(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	return errors.Join(err, f.Close())
}

func writeOutput(post string, count int) error {
	path := os.Getenv("GITHUB_OUTPUT")
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "post=%s\ncount=%d\n", post, count)
	return errors.Join(err, f.Close())
}

// fetchNew returns the bookmarks newer than last, newest first. On the first run
// (last is nil) it returns only the latest minLinks, not the whole history.
func fetchNew(baseURL, tag string, last *state) ([]bookmark, error) {
	page, err := url.Parse(strings.TrimRight(baseURL, "/") + "/tag/" + url.PathEscape(tag))
	if err != nil {
		return nil, err
	}

	found := map[int]bookmark{}
	for page != nil {
		bookmarks, next, err := fetchPage(page)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", page, err)
		}
		fresh := false
		for _, b := range bookmarks {
			if last == nil || b.ID > last.LastID {
				found[b.ID] = b
				fresh = true
			}
		}
		if !fresh || last == nil {
			break
		}
		page = next
	}

	result := make([]bookmark, 0, len(found))
	for _, b := range found {
		result = append(result, b)
	}
	slices.SortFunc(result, func(a, b bookmark) int { return cmp.Compare(b.ID, a.ID) })
	if last == nil && len(result) > minLinks {
		result = result[:minLinks]
	}
	return result, nil
}

// fetchPage returns the bookmarks on a tag page and the next page's URL, if any.
func fetchPage(page *url.URL) ([]bookmark, *url.URL, error) {
	req, err := http.NewRequest(http.MethodGet, page.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "betula-links")
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("unexpected status %s", resp.Status)
	}
	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		return nil, nil, err
	}

	total := doc.Find(".mv-count")
	if total.Length() == 0 {
		return nil, nil, errors.New("this does not look like a Betula tag page")
	}
	var bookmarks []bookmark
	for _, entry := range doc.Find("article.h-entry").EachIter() {
		b, err := parseEntry(entry, page)
		if err != nil {
			return nil, nil, err
		}
		bookmarks = append(bookmarks, b)
	}
	if len(bookmarks) == 0 && strings.TrimSpace(total.Text()) != "0" {
		return nil, nil, errors.New("no bookmarks could be parsed")
	}

	href, ok := doc.Find("a.paginator-entry[rel~=next]").Attr("href")
	if !ok {
		return bookmarks, nil, nil
	}
	next, err := page.Parse(href)
	return bookmarks, next, err
}

func parseEntry(entry *goquery.Selection, page *url.URL) (bookmark, error) {
	id, err := strconv.Atoi(entry.AttrOr("id", ""))
	if err != nil {
		return bookmark{}, fmt.Errorf("bookmark id: %w", err)
	}
	link := entry.Find(".p-name a.u-url").First()
	href, ok := link.Attr("href")
	if !ok {
		return bookmark{}, fmt.Errorf("bookmark %d has no link", id)
	}

	// For a remark (repost), the first .e-content is the remark's own text.
	content := entry.Find(".e-content").First()
	content.Find(".actor-link").Remove()
	for _, a := range content.Find("a[href]").EachIter() {
		if u, err := page.Parse(a.AttrOr("href", "")); err == nil {
			a.SetAttr("href", u.String())
		}
	}
	html, err := content.Html()
	if err != nil {
		return bookmark{}, err
	}
	description, err := htmltomarkdown.ConvertString(html)
	if err != nil {
		return bookmark{}, fmt.Errorf("bookmark %d description: %w", id, err)
	}

	// Mycomarkup lists use "*", so "- " lines arrive as plain text and get
	// escaped. Turn them back into the lists they were meant to be.
	description = escapedBullet.ReplaceAllString(description, "- ")

	return bookmark{
		ID:          id,
		URL:         href,
		Title:       strings.Join(strings.Fields(link.Text()), " "),
		Description: strings.TrimSpace(description),
	}, nil
}

func render(bookmarks []bookmark, now time.Time) string {
	items := make([]string, len(bookmarks))
	for i, b := range bookmarks {
		items[i] = fmt.Sprintf("### [%s](<%s>)", titleEscaper.Replace(b.Title), urlEscaper.Replace(b.URL))
		if b.Description != "" {
			items[i] += "\n\n" + indent(b.Description)
		}
	}
	// Keep Hugo from reading braces in third-party text as shortcodes.
	body := strings.ReplaceAll(strings.Join(items, "\n\n"), "{{", "&#123;&#123;")

	return fmt.Sprintf(`---
title: Links for %s
author: Giovanni Lanzani
date: %sT00:00:00Z
url: /%s
draft: true
tags:
  - links
---

%s
`, now.Format("January 2, 2006"), now.Format(time.DateOnly), now.Format("2006/links-01-02"), body)
}

// indent nests text under a list item, leaving blank lines empty.
func indent(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			lines[i] = ""
		} else {
			lines[i] = "  " + line
		}
	}
	return strings.Join(lines, "\n")
}
