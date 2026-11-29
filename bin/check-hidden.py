#!/usr/bin/env python3
"""Check hidden articles against actual bilingual production outputs."""

from __future__ import annotations

import argparse
import json
import tempfile
from pathlib import Path

from test_site import ROOT, run_hugo_process


def write(path: Path, value: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(value, encoding="utf-8")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--hugo", default="hugo")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="oink-hidden-") as temp:
        site = Path(temp)
        public = site / "public"
        config = {
            "baseURL": "https://example.org/",
            "title": "Discovery fixture",
            "theme": ROOT.name,
            "themesDir": str(ROOT.parent),
            "defaultContentLanguage": "en",
            "languages": {
                "en": {"weight": 1, "locale": "en-US"},
                "zh": {"weight": 2, "locale": "zh-CN"},
            },
            "taxonomies": {
                "tag": "tags", "category": "categories",
                "author": "authors", "series": "series",
            },
            "outputs": {
                "home": ["HTML", "RSS", "LLMS", "NAVJSON", "markdown", "print"],
                "section": ["HTML", "RSS", "markdown", "print"],
                "page": ["HTML", "markdown", "print"],
                "taxonomy": ["HTML", "RSS"],
                "term": ["HTML", "RSS"],
            },
            "params": {
                "offline_search": True,
                "offline_search_index": "content",
                "ui": {"blog_index_toggle": True, "blog_index_size": 1,
                       "compare": True, "backlinks": True, "dark_mode": True},
            },
            "markup": {"goldmark": {"renderer": {"unsafe": True}}},
        }
        write(site / "hugo.json", json.dumps(config))
        for lang in ("en", "zh"):
            for section in ("blog", "docs", "book"):
                write(site / f"content/{section}/_index.{lang}.md",
                      f'---\ntitle: {section}\noutputs: [HTML, RSS, markdown, print, LLMSFULL]\n---\n')
        hidden = {
            "sugar": "hidden: true",
            "native": "build:\n  list: never\n  render: always",
            "conflict": "hidden: true",
            "invalid": 'hidden: "false"',
            "unrendered": "hidden: true\nbuild:\n  render: never",
            "unlisted-unrendered": "build:\n  list: never\n  render: never",
        }
        excluded = {
            "draft": "draft: true", "future": "publishDate: 2999-01-01",
            "expired": "expiryDate: 2000-01-01",
        }
        hidden.update({name: f"hidden: true\n{setting}" for name, setting in excluded.items()})
        for name, option in hidden.items():
            for lang in ("en", "zh"):
                # One language controls the group; explicit false cannot leak it.
                setting = option if lang == "en" else ("hidden: false" if name == "conflict" else "")
                if name in excluded and lang == "zh":
                    # Excluded originals have no Hugo Page. The documented
                    # boundary requires a flag on the published translation.
                    setting = "hidden: true"
                write(site / f"content/blog/{name}/index.{lang}.md", f"""---
title: HIDDEN_TITLE_{name}_{lang}
date: 2026-01-02
tags: [shared, hidden-only, translation-scope]
categories: [shared, hidden-only]
authors: [shared, hidden-only]
series: [shared, hidden-only]
{setting}
---
## HIDDEN_HEADING_{name}_{lang}

HIDDEN_BODY_{name}_{lang} 世界 🔒

[Public article](../public/)
""")
        write(site / "content/blog/sugar/proof.txt", "Hidden resources remain accessible.")
        for lang in ("en", "zh"):
            setting = "hidden: true" if lang == "en" else ""
            write(site / f"content/AGENTS.{lang}.md", f"---\ntitle: HIDDEN_TITLE_agents\n{setting}\n---\nHIDDEN_BODY_agents\n")
        for section in ("blog", "docs", "book"):
            for lang in ("en", "zh"):
                write(site / f"content/{section}/public.{lang}.md", f"""---
title: PUBLIC_TITLE_{section}_{lang}
date: 2026-01-01
tags: [{"shared, translation-scope" if lang == "en" else "shared"}]
categories: [shared]
authors: [shared]
series: [shared]
---
PUBLIC_BODY_{section}_{lang}
""")
                if section != "blog":
                    write(site / f"content/{section}/private.{lang}.md", f"""---
title: HIDDEN_TITLE_{section}_{lang}
hidden: true
---
HIDDEN_BODY_{section}_{lang}
""")

        def build() -> str:
            result = run_hugo_process(
                [args.hugo, "--source", str(site), "--destination", str(public),
                 "--cleanDestinationDir", "--environment", "production", "--printPathWarnings"],
                capture_output=True, text=True, check=False,
            )
            assert result.returncode == 0, result.stdout + result.stderr
            return result.stdout + result.stderr

        log = build()
        assert "conflicting hidden states" in log, log
        assert "hidden must be a boolean" in log, log
        private_urls = [f"{prefix}{format_prefix}{section}/{name}/" for prefix in ("", "zh/")
                        for format_prefix in ("", "_print/")
                        for section, names in (("blog", hidden), ("docs", ["private"]),
                                               ("book", ["private"])) for name in names]
        private_urls += [f"{prefix}{format_prefix}agents/" for prefix in ("", "zh/")
                         for format_prefix in ("", "_print/")]
        # This term is discoverable in English, but its Chinese translation
        # has only hidden members. Sitemap alternates must respect that too.
        private_urls += ["zh/tags/translation-scope/"]

        def check_outputs() -> None:
            scanned = 0
            for path in public.rglob("*"):
                if not path.is_file() or path.suffix not in {".html", ".md", ".txt", ".xml", ".json"}:
                    continue
                relative = path.relative_to(public).as_posix()
                if any(relative.startswith(url) for url in private_urls):
                    continue
                body = path.read_text(encoding="utf-8")
                assert "HIDDEN_TITLE_" not in body, relative
                assert "HIDDEN_BODY_" not in body, relative
                assert "HIDDEN_HEADING_" not in body, relative
                for url in private_urls:
                    assert f"/{url}" not in body, (relative, url)
                assert "hidden-only" not in body or "/hidden-only/" in relative, relative
                scanned += 1
            assert scanned > 30, scanned
            for prefix, lang in (("", "en"), ("zh/", "zh")):
                for name in hidden:
                    path = public / f"{prefix}blog/{name}/index.html"
                    unrendered = name in {"unrendered", "unlisted-unrendered", *excluded}
                    if unrendered and lang == "en":
                        assert not path.exists(), "respect native rendering and publication exclusions"
                        continue
                    html = path.read_text()
                    assert f"HIDDEN_BODY_{name}_{lang}" in html
                    assert '<meta name="robots" content="noindex, follow">' in html
                    if not unrendered:
                        assert "data-td-compare" in html, "hidden translations must remain readable"
                index = (public / f"{prefix}blog/index.html").read_text()
                assert f"PUBLIC_TITLE_blog_{lang}" in index
                for form in ("table", "gallery", "cards", "list"):
                    assert f'data-td-blog-form="{form}"' in index, form
                assert "/blog/sugar/" not in (public / f"{lang}/sitemap.xml").read_text()
                for path in (public / prefix).glob("offline-search-index.*.json"):
                    assert "PUBLIC_BODY_" in path.read_text() or "PUBLIC_TITLE_" in path.read_text()
            assert (public / "blog/sugar/proof.txt").read_text() == "Hidden resources remain accessible."
            print(f"PASS: scanned {scanned} public text outputs; bilingual direct links and resources work")

        check_outputs()
        # Exceed the search split threshold with public text, then inspect both
        # index and body resources rather than just what the browser displays.
        write(site / "content/blog/large.md", '---\ntitle: Large public page\n---\n' + "public search text " * 125000)
        build()
        assert list(public.glob("offline-search-body.*.json")), "split body index was not exercised"
        check_outputs()

        # Hand-authored links are intentional publication, independent of
        # automatic discovery and without changing hidden target rendering.
        write(site / "content/manual.md", '---\ntitle: Manual reference\n---\n[Shared link]({{< relref "/blog/sugar" >}})\n')
        build()
        assert 'href="/blog/sugar/"' in (public / "manual/index.html").read_text()

        # Turning the flag off restores all translated discovery entries at
        # the original URLs; there is no special route or source rewrite.
        source = site / "content/blog/sugar/index.en.md"
        write(source, source.read_text().replace("hidden: true", "hidden: false"))
        build()
        for prefix, lang in (("", "en"), ("zh/", "zh")):
            assert f"HIDDEN_TITLE_sugar_{lang}" in (public / f"{prefix}blog/index.html").read_text()
            assert f"{prefix}blog/sugar/" in (public / f"{lang}/sitemap.xml").read_text()
            assert 'content="index, follow"' in (public / f"{prefix}blog/sugar/index.html").read_text()
        print("PASS: native build options, invalid/conflicting input, split search, manual links and restoration")
        print("PASS: published peers of draft/future/expired originals stay hidden with their explicit flag")


if __name__ == "__main__":
    main()
