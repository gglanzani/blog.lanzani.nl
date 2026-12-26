# /// script
# requires-python = ">=3.12"
# dependencies = [
#   "beautifulsoup4==4.13.4",
#   "markdownify==1.1.0",
# ]
# ///
"""Draft a link post from the newest Betula bookmarks carrying a given tag.

Betula has no JSON API and its RSS feed only covers five days (without bookmark
ids), so this reads the public, paginated /tag/<name> page instead.

Environment: BETULA_URL, BETULA_TAG. When a post is written, its path and link
count are appended to $GITHUB_OUTPUT.
"""

import json
import os
import re
import textwrap
from datetime import UTC, datetime
from pathlib import Path
from urllib.parse import quote, urljoin
from urllib.request import Request, urlopen

from bs4 import BeautifulSoup
from markdownify import markdownify

MIN_LINKS = 5
ROOT = Path(__file__).resolve().parent.parent
STATE = ROOT / "data" / "betula.json"


def parse_page(html, page_url):
    """Return the bookmarks on a tag page, and the next page's URL (or None)."""
    soup = BeautifulSoup(html, "html.parser")
    if soup.select_one(".mv-count") is None:
        raise RuntimeError(f"{page_url} does not look like a Betula tag page")

    bookmarks = []
    for entry in soup.select("article.h-entry"):
        link = entry.select_one(".p-name a.u-url")
        # For a remark (repost), the first .e-content is the remark's own text.
        content = entry.select_one(".e-content")
        for actor in content.select(".actor-link"):
            actor.decompose()
        for a in content.select("a[href]"):
            a["href"] = urljoin(page_url, a["href"])
        bookmarks.append(
            {
                "id": int(entry["id"]),
                "url": link["href"],
                "title": " ".join(link.get_text().split()),
                "description": markdownify(
                    content.decode_contents(), heading_style="ATX", bullets="-"
                ).strip(),
            }
        )

    if not bookmarks and soup.select_one(".mv-count").get_text(strip=True) != "0":
        raise RuntimeError(f"No bookmarks could be parsed from {page_url}")
    following = soup.select_one("a.paginator-entry[rel~=next]")
    return bookmarks, urljoin(page_url, following["href"]) if following else None


def fetch_new(base_url, tag, last_id):
    """Return bookmarks newer than last_id, newest first.

    Without a last_id (first run) only the latest MIN_LINKS are returned, rather
    than the whole history.
    """
    url = f"{base_url.rstrip('/')}/tag/{quote(tag, safe='')}"
    found = {}
    while url:
        request = Request(url, headers={"User-Agent": "betula-links"})
        with urlopen(request, timeout=30) as response:
            bookmarks, url = parse_page(response.read(), url)
        fresh = [b for b in bookmarks if last_id is None or b["id"] > last_id]
        found.update((b["id"], b) for b in fresh)
        if not fresh or last_id is None:
            break
    newest_first = sorted(found.values(), key=lambda b: b["id"], reverse=True)
    return newest_first[:MIN_LINKS] if last_id is None else newest_first


def render(bookmarks, now):
    items = []
    for b in bookmarks:
        title = re.sub(r"([\\`*_\[\]<>])", r"\\\1", b["title"])
        url = quote(b["url"], safe="%/:=&?~#+!$,;'@()*[]")
        item = f"- [{title}](<{url}>)"
        if b["description"]:
            item += "\n\n" + textwrap.indent(b["description"], "  ")
        items.append(item)
    # Keep Hugo from reading braces in third-party text as shortcodes.
    body = "\n\n".join(items).replace("{{", "&#123;&#123;")
    return f"""---
title: Links for {now:%B} {now.day}, {now.year}
author: Giovanni Lanzani
date: {now:%Y-%m-%d}T00:00:00Z
url: /{now:%Y}/links-{now:%m-%d}
draft: true
tags:
  - links
---

{body}
"""


def main():
    last_id = json.loads(STATE.read_text())["last_id"] if STATE.exists() else None
    bookmarks = fetch_new(os.environ["BETULA_URL"], os.environ["BETULA_TAG"], last_id)
    print(f"{len(bookmarks)} new bookmark(s) since id {last_id}")
    if len(bookmarks) < MIN_LINKS:
        return

    now = datetime.now(UTC)
    post = ROOT / "content" / "posts" / f"{now:%Y-%m-%d}-links.md"
    with post.open("x") as f:  # never overwrite an existing post
        f.write(render(bookmarks, now))
    STATE.parent.mkdir(exist_ok=True)
    STATE.write_text(json.dumps({"last_id": bookmarks[0]["id"]}) + "\n")

    path = post.relative_to(ROOT)
    print(f"Wrote {path}")
    if output := os.environ.get("GITHUB_OUTPUT"):
        with open(output, "a") as f:
            f.write(f"post={path}\ncount={len(bookmarks)}\n")


if __name__ == "__main__":
    main()
