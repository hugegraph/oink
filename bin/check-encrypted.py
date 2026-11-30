#!/usr/bin/env python3
"""Build bilingual encrypted fixtures and scan real outputs, logs and failures.

Python is a development/CI dependency only. Pass --fixture DIR to retain the
successful site (and its public/ directory) for independent browser checks.
"""

from __future__ import annotations

import argparse
from collections.abc import Callable
import base64
import hashlib
import json
import os
import re
import shutil
import subprocess
import tempfile
import time
from pathlib import Path

from test_site import ROOT, run_hugo_process

PASSWORD = "test-only-🔐-OINK-7d57b8a1"
SECRET = "test-only-CI-秘密-659a04fd"
CONFLICT = "conflicting-test-password-1a7f0f64"
FORBIDDEN = (PASSWORD, SECRET, CONFLICT, "PRIVATE_BODY_7d57b8a1", "PRIVATE_HEADING_7d57b8a1",
             "PRIVATE_CODE_7d57b8a1", "PRIVATE_TAB_7d57b8a1", "PRIVATE_ATTACHMENT_7d57b8a1",
             "PRIVATE_HEADER_7d57b8a1")
PAYLOAD = re.compile(r'<script\b[^>]*data-td-encrypted-payload[^>]*>(.*?)</script>', re.S)


def write(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


def article(path: Path, params: dict, body: str) -> None:
    # JSON front matter is native Hugo syntax and avoids a test-only YAML parser.
    write(path, json.dumps(params, ensure_ascii=False) + "\n\n" + body + "\n")


def configuration(site: Path) -> dict:
    config = {
        "baseURL": "https://example.org/", "title": "Encryption fixture",
        "theme": ROOT.name, "themesDir": str(ROOT.parent),
        "defaultContentLanguage": "en",
        "languages": {"en": {"weight": 1, "label": "English", "locale": "en-US"},
                      "zh": {"weight": 2, "label": "简体中文", "locale": "zh-CN"}},
        "taxonomies": {"tag": "tags", "category": "categories", "series": "series"},
        "outputs": {"home": ["HTML", "RSS", "markdown", "print", "LLMS", "NAVJSON"],
                    "section": ["HTML", "RSS", "markdown", "print", "LLMSFULL"],
                    "page": ["HTML", "markdown", "print"],
                    "taxonomy": ["HTML", "RSS"], "term": ["HTML", "RSS"]},
        "params": {"encrypted": True, "offline_search": True, "offline_search_index": "content",
                   "ui": {"compare": True, "reading_time": True, "backlinks": True,
                          "blog_index_toggle": True, "dark_mode": True}},
        "markup": {"goldmark": {"renderer": {"unsafe": True}, "extensions": {
            "passthrough": {"enable": True, "delimiters": {
                "block": [["\\[", "\\]"], ["$$", "$$"]],
                "inline": [["\\(", "\\)"]]}}}}},
    }
    write(site / "hugo.json", json.dumps(config))
    for lang in ("en", "zh"):
        for section in ("blog", "docs", "book"):
            params = {"title": section.title()}
            if section == "book":
                params["outputs"] = ["HTML", "RSS", "markdown", "print", "LLMSFULL", "BookManifest"]
            article(site / f"content/{section}/_index.{lang}.md", params, "")
    return config


def scan_bytes(value: bytes, where: str) -> None:
    for marker in FORBIDDEN:
        for encoded in (marker.encode(), json.dumps(marker, ensure_ascii=True)[1:-1].encode()):
            assert encoded not in value, f"protected plaintext leaked: {where}"


def scan_tree(directory: Path) -> int:
    count = 0
    for path in directory.rglob("*"):
        if path.is_file():
            scan_bytes(path.read_bytes(), str(path.relative_to(directory)))
            count += 1
    return count


def digest(directory: Path) -> dict[str, str]:
    return {p.relative_to(directory).as_posix(): hashlib.sha256(p.read_bytes()).hexdigest()
            for p in directory.rglob("*") if p.is_file()}


def check_excluded_translations(root: Path, build: Callable[..., subprocess.CompletedProcess[str]]) -> None:
    # Unlike render:never, Hugo entirely removes these sources from its
    # page model. A published translation must still inherit their policy.
    excluded = {"draft": {"draft": True}, "future": {"publishDate": "2999-01-01"},
                "expired": {"expiryDate": "2000-01-01"}, "translation-key": {"draft": True},
                "translation-key-shadow": {"draft": True},
                "language-roots": {"draft": True}, "custom-suffix": {"draft": True},
                "language-case": {"draft": True}, "language-wrapper": {"draft": True},
                "normalized-name": {"draft": True}, "disabled-language": {}, "disabled-roots": {},
                "undeclared-disabled": {}}
    for name, exclusion in excluded.items():
        sibling = root / f"excluded-{name}"
        config = configuration(sibling)
        same_path = name not in {"translation-key", "translation-key-shadow"}
        original = "blog/private/index.en.md" if same_path else "blog/original.en.md"
        translation = "blog/private/index.zh.md" if same_path else "blog/translated.zh.md"
        original_file = sibling / "content" / original
        translation_file = sibling / "content" / translation
        output_path = "blog/private" if same_path else "blog/translated"
        if name == "language-case":
            original_file = sibling / "content/blog/private/index.EN.md"
        if name == "language-wrapper":
            original_file = sibling / "content/blog/private/index._language_en_.md"
        if name == "normalized-name":
            original_file = sibling / "content/blog/My Post.en.md"
            translation_file = sibling / "content/blog/my-post.zh.md"
            output_path = "blog/my-post"
        if name == "custom-suffix":
            config["mediaTypes"] = {"text/markdown": {"suffixes": ["md", "markdown", "mdown", "privmd"]}}
            write(sibling / "hugo.json", json.dumps(config))
            original_file = sibling / "content/blog/private/index.en.privmd"
        if name in {"disabled-language", "disabled-roots", "undeclared-disabled"}:
            config["defaultContentLanguage"] = "zh"
            config["defaultContentLanguageInSubdir"] = True
            config["disableLanguages"] = ["en"]
            if name == "undeclared-disabled":
                config["languages"].pop("en")
            write(sibling / "hugo.json", json.dumps(config))
        if name in {"language-roots", "disabled-roots"}:
            config["languages"]["en"]["contentDir"] = "english"
            config["languages"]["zh"]["contentDir"] = "chinese"
            write(sibling / "hugo.json", json.dumps(config))
            original_file = sibling / "english/blog/private.md"
            translation_file = sibling / "chinese/blog/private.md"
        key = {} if same_path else {"translationKey": "private-independent-paths"}
        source_params = {"title": "Excluded original", "password": PASSWORD,
                         "internal_notes": "PRIVATE_HEADER_7d57b8a1", **key, **exclusion}
        translation_params = {"title": "Published translation", **key}
        if name == "translation-key-shadow":
            source_params["params"] = {"translationKey": "source-shadow"}
            translation_params["params"] = {"translationKey": "visible-shadow"}

        def write_original() -> None:
            # Exercise Hugo's three native front matter decoders, including
            # a private custom header that must never reach any output.
            if name in {"future", "expired"}:
                delimiter, separator = ("---", ": ") if name == "future" else ("+++", " = ")
                header = "\n".join(k + separator + json.dumps(v, ensure_ascii=False)
                                   for k, v in source_params.items())
                write(original_file,
                      f"{delimiter}\n{header}\n{delimiter}\nPRIVATE_BODY_7d57b8a1_original\n")
            else:
                article(original_file, source_params, "PRIVATE_BODY_7d57b8a1_original")

        write_original()
        article(translation_file, translation_params,
                "PRIVATE_BODY_7d57b8a1_translation")
        result = build(sibling)
        assert result.returncode == 0, f"excluded peer policy failed: {name}\n{result.stderr}"
        html = (sibling / f"public/zh/{output_path}/index.html").read_text()
        assert PAYLOAD.search(html), f"excluded peer was silently made public: {name}"
        original_path = output_path if same_path else "blog/original"
        assert not (sibling / f"public/{original_path}/index.html").exists()
        if name in {"disabled-language", "disabled-roots", "undeclared-disabled"}:
            assert not (sibling / "public/en").exists(), "metadata scan enabled a disabled publication"
        scan_tree(sibling / "public")
        native_output = sibling / "public-native"
        assert build(sibling, native=True, destination=native_output).returncode != 0
        scan_tree(native_output)
        # A secret or policy conflict on an omitted original must also
        # remain a hard failure, leaving this successful publication intact.
        before = digest(sibling / "public")
        if same_path:
            source_params.pop("password")
            source_params["password_env"] = "OINK_TEST_MISSING"
            write_original()
        else:
            article(translation_file,
                    {**translation_params, "title": "Conflicting translation", "password": CONFLICT},
                    "PRIVATE_BODY_7d57b8a1_translation")
        assert build(sibling).returncode != 0, f"excluded peer failure was ignored: {name}"
        assert digest(sibling / "public") == before
    print("PASS: excluded translations inherit encryption across language roots and translationKey paths, or fail closed")

def main() -> None:
    if not __debug__:
        raise SystemExit("Publication checks require Python assertions; remove -O/PYTHONOPTIMIZE")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--hugo", default="hugo")
    parser.add_argument("--helper", required=True, help="compiled oink-encrypt executable")
    parser.add_argument("--fixture", type=Path, help="retain a new/empty successful fixture directory")
    args = parser.parse_args()
    helper = shutil.which(args.helper)
    hugo = shutil.which(args.hugo)
    if not helper or not hugo:
        parser.error("--helper and --hugo must identify executable files")
    helper, hugo = str(Path(helper).resolve()), str(Path(hugo).resolve())
    if args.fixture and args.fixture.exists() and any(args.fixture.iterdir()):
        parser.error("--fixture must be a new or empty directory")

    # Do not inherit ambient test secrets or a different theme into this fixture.
    environment = {key: value for key, value in os.environ.items()
                   if key not in {"HUGO_THEME", "HUGO_THEMESDIR", "OINK_TEST_SECRET", "OINK_TEST_MISSING"}}
    environment["OINK_TEST_SECRET"] = SECRET

    def command(site: Path) -> list[str]:
        return [helper, "--hugo", hugo, "--source", str(site)]

    def build(site: Path, *, native: bool = False, destination: Path | None = None) -> subprocess.CompletedProcess[str]:
        cmd = [hugo, "--source", str(site)] if native else command(site)
        if destination is not None:
            cmd += ["--destination", str(destination)]
        result = run_hugo_process(cmd, env=environment, cwd=ROOT,
                                  capture_output=True, text=True, check=False)
        scan_bytes((result.stdout + result.stderr).encode(), "build log")
        assert not list(site.glob(".oink-encrypted-*")), "private build directory survived"
        return result

    with tempfile.TemporaryDirectory(prefix="oink-encrypted-check-") as temporary:
        root = Path(temporary)
        site = args.fixture.resolve() if args.fixture else root / "success"
        configuration(site)
        protected = ("blog/protected", "blog/combined", "blog/secret", "docs/guide", "book/chapter")
        plain = ("plain", "empty", "message", "hidden")
        hidden_names = ("hidden", "combined")
        # The independent encryption PR uses Hugo's native hiding. Once the
        # Hidden feature is present, exercise its shorthand as well.
        sugar = (ROOT / "layouts/_partials/discovery/hidden.html").is_file()
        if sugar:
            plain += ("sugar-hidden",)
            protected += ("blog/sugar-combined",)
            hidden_names += ("sugar-hidden", "sugar-combined")
        for lang in ("en", "zh"):
            for name in plain:
                params = {"title": f"PUBLIC_{name}_{lang}", "date": "2026-01-01"}
                if name == "empty":
                    params["password"] = ""
                if name == "message":
                    params["message"] = "A hint alone keeps this public"
                if name == "hidden":
                    params["build"] = {"list": "never", "render": "always"}
                if name == "sugar-hidden" and lang == "en":
                    params["hidden"] = True
                article(site / f"content/blog/{name}/index.{lang}.md", params,
                        f"PUBLIC_BODY_{name}_{lang}")
            for name in protected:
                params = {"title": f"PUBLIC_TITLE_{name.replace('/', '_')}_{lang}",
                          "date": "2026-01-02", "tags": ["preview"], "categories": ["review"],
                          "series": ["tests"], "summary": f"PUBLIC_SUMMARY_{lang}"}
                if name != "blog/protected":
                    params["description"] = f"PUBLIC_DESCRIPTION_{lang}"
                if lang == "en":
                    params["password_env" if name == "blog/secret" else "password"] = (
                        "OINK_TEST_SECRET" if name == "blog/secret" else PASSWORD)
                if name == "blog/protected":
                    params["message"] = "Small group preview / 小范围试阅"
                if name == "blog/combined":
                    params["build"] = {"list": "never", "render": "always"}
                if name == "blog/sugar-combined" and lang == "en":
                    params["hidden"] = True
                body = f"""## PRIVATE_HEADING_7d57b8a1_{lang}

PRIVATE_BODY_7d57b8a1_{lang} 世界 🔐

### PRIVATE_HEADING_7d57b8a1_detail_{lang}

```go
fmt.Println("PRIVATE_CODE_7d57b8a1")
```

$$ E = mc^2 $$

{{{{< tabs >}}}}{{{{< tab label="First" >}}}}PRIVATE_TAB_7d57b8a1{{{{< /tab >}}}}
{{{{< tab label="Second" >}}}}Second private tab{{{{< /tab >}}}}{{{{< /tabs >}}}}

[Public article](/blog/plain/)
[Home](/)
[Source page](https://github.com/hugegraph/oink/blob/main/README.md)
[External page](https://public.example.net/public.php)
"""
                article(site / f"content/{name}/index.{lang}.md", params, body)
        # Force the independently published search-body file, not only the index.
        article(site / "content/blog/large.md", {"title": "Large public article"},
                "public search body " * 125000)
        write(site / "content/blog/snippet.txt", '{{< callout >}}PUBLIC_CONTENT_SNIPPET{{< /callout >}}')
        article(site / "content/blog/include.md", {"title": "Public include"},
                '{{< include file="/blog/snippet.txt" code=true >}}')
        result = build(site)
        assert result.returncode == 0, result.stdout + result.stderr
        assert "PUBLIC_CONTENT_SNIPPET" in (site / "public/blog/include/index.html").read_text()
        write(site / "build.log", result.stdout + result.stderr)
        public = site / "public"
        assert list(public.glob("offline-search-body.*.json")), "split search body was not exercised"
        envelopes = []
        for prefix, lang in (("", "en"), ("zh/", "zh")):
            for name in protected:
                html = (public / f"{prefix}{name}/index.html").read_text()
                match = PAYLOAD.search(html)
                assert match, (prefix, name, "missing encrypted envelope")
                envelope = json.loads(match.group(1))
                assert envelope["v"] == 1 and envelope["iterations"] == 600000
                assert len(base64.b64decode(envelope["salt"], validate=True)) == 16
                assert len(base64.b64decode(envelope["iv"], validate=True)) == 12
                assert len(base64.b64decode(envelope["ciphertext"], validate=True)) > 16
                envelopes.append(envelope)
                assert '<noscript>' in html and 'type="password"' in html
                assert "data-td-compare" in html, "comparison must use protected translations"
                assert 'name="password"' not in html and 'name="pwd"' not in html
            for name in plain:
                html = (public / f"{prefix}blog/{name}/index.html").read_text()
                assert f"PUBLIC_BODY_{name}_{lang}" in html
                assert not PAYLOAD.search(html)
            index = (public / f"{prefix}blog/index.html").read_text()
            assert f"PUBLIC_TITLE_blog_protected_{lang}" in index
            assert f"PUBLIC_SUMMARY_{lang}" in index
            assert f"PUBLIC_TITLE_blog_combined_{lang}" not in index
            assert f"PUBLIC_hidden_{lang}" not in index
            if sugar:
                assert f"PUBLIC_sugar-hidden_{lang}" not in index
                assert f"PUBLIC_TITLE_blog_sugar-combined_{lang}" not in index
                for name in ("sugar-hidden", "sugar-combined"):
                    assert 'content="noindex, follow"' in (public / f"{prefix}blog/{name}/index.html").read_text()
            for file in ("index.xml", "llms.txt", "navigation.json", "docs/llms-full.txt",
                         "blog/index.md", "_print/blog/index.html", "book/book.json"):
                assert (public / prefix / file).is_file(), (prefix, file)
        assert list(public.rglob("sitemap.xml"))
        assert len({p["salt"] for p in envelopes}) == len(envelopes)
        assert len({p["iv"] for p in envelopes}) == len(envelopes)
        # Native list:never must stay absent from every automatic output while
        # its original per-page HTML/Markdown/Print documents remain usable.
        direct = tuple(f"{prefix}{output}blog/{name}/" for prefix in ("", "zh/")
                       for output in ("", "_print/") for name in hidden_names)
        for path in public.rglob("*"):
            if path.is_file() and not path.relative_to(public).as_posix().startswith(direct):
                value = path.read_bytes()
                for marker in (b"PUBLIC_hidden_", b"PUBLIC_BODY_hidden_", b"PUBLIC_TITLE_blog_combined_",
                               b"PUBLIC_sugar-hidden_", b"PUBLIC_BODY_sugar-hidden_", b"PUBLIC_TITLE_blog_sugar-combined_"):
                    assert marker not in value, f"unlisted page advertised: {path}"
        assert list(public.rglob("*.css")) and list(public.rglob("*.woff2")), "theme assets must remain public"
        count = scan_tree(public)
        print(f"PASS: {count} published files contain no protected body, heading, code, attachment or password")
        print("PASS: bilingual policy, metadata, four native visibility states and all enabled outputs")

        # Ordinary sites retain the original Hugo command, including an empty
        # password and a message without a password.
        ordinary = root / "ordinary"
        config = configuration(ordinary)
        config["params"]["encrypted"] = False
        write(ordinary / "hugo.json", json.dumps(config))
        for name, params in (("plain", {}), ("empty", {"password": ""}), ("message", {"message": "Hint"})):
            article(ordinary / f"content/blog/{name}.md", {"title": name, **params}, "Ordinary public body")
        write(ordinary / "content/blog/snippet.txt", '{ function example() { return "PUBLIC_CONTENT_SNIPPET"; } }')
        article(ordinary / "content/blog/include.md", {"title": "Public include"},
                '{{< include file="/blog/snippet.txt" code=true >}}')
        assert build(ordinary, native=True).returncode == 0
        assert "PUBLIC_CONTENT_SNIPPET" in (ordinary / "public/blog/include/index.html").read_text()
        print("PASS: ordinary Hugo builds plain, empty-password and message-only articles")

        check_excluded_translations(root, build)

        multihost = root / "multihost"
        config = configuration(multihost)
        for lang in ("en", "zh"):
            config["languages"][lang]["baseURL"] = f"https://{lang}.example.org/"
            article(multihost / f"content/blog/public.{lang}.md", {"title": "Public page"}, "Public page body")
            params = {"title": "Private page"}
            if lang == "en":
                params["password"] = PASSWORD
            article(multihost / f"content/blog/private.{lang}.md", params,
                    "PRIVATE_BODY_7d57b8a1\n[Home](/)\n[Public page](/blog/public/)")
        write(multihost / "hugo.json", json.dumps(config))
        assert build(multihost).returncode == 0, "multihost public page links were rejected"
        for lang in ("en", "zh"):
            assert PAYLOAD.search((multihost / f"public/{lang}/blog/private/index.html").read_text())
        scan_tree(multihost / "public")
        print("PASS: multihost pages inherit protection and retain home/public-page links")

        for prefix in ("/", "/sub/"):
            relative = root / ("relative-root" if prefix == "/" else "relative-prefix")
            config = configuration(relative)
            config["baseURL"] = prefix
            write(relative / "hugo.json", json.dumps(config))
            article(relative / "content/blog/public.md", {"title": "Public page"}, "Public body")
            article(relative / "content/blog/private.md", {"title": "Private", "password": PASSWORD},
                    "PRIVATE_BODY_7d57b8a1\n[Public page](../public/)\n[Home](" + prefix + ")")
            assert build(relative).returncode == 0, f"hostless baseURL was rejected: {prefix}"
            assert PAYLOAD.search((relative / "public/blog/private/index.html").read_text())
            scan_tree(relative / "public")
            article(relative / "content/blog/private.md", {"title": "Private", "password": PASSWORD},
                    "PRIVATE_BODY_7d57b8a1\n[Private attachment](" + prefix + "private.pdf)")
            write(relative / "static/private.pdf", "PRIVATE_ATTACHMENT_7d57b8a1")
            before = digest(relative / "public")
            assert build(relative).returncode != 0, "hostless site bypassed attachment validation"
            assert digest(relative / "public") == before
        print("PASS: hostless root/subpath deployments keep public links and reject attachments")

        failures = {
            "missing-secret": ({"password_env": "OINK_TEST_MISSING"}, "", {}),
            "explicit-intent": ({"encrypted": True}, "", {}),
            "invalid-password": ({"password": 123}, "", {}),
            "conflicting-translations": ({"password": PASSWORD}, "", {}),
            "bundle-attachment": ({"password": PASSWORD}, "", {"content/blog/private/proof.txt": "attachment"}),
            "authored-image": ({"password": PASSWORD, "images": ["/private.png"]}, "", {"static/private.png": "attachment"}),
            "markdown-only-bundle": ({"password": PASSWORD, "outputs": ["markdown"]}, "", {"content/blog/private/proof.txt": "attachment"}),
            "markdown-missing-secret": ({"password_env": "OINK_TEST_MISSING", "outputs": ["markdown"]}, "", {}),
            "headless-bundle": ({"password": PASSWORD, "build": {"list": "never", "render": "never"}}, "", {"content/blog/private/proof.txt": "attachment"}),
            "mounted-headless-bundle": ({"password": PASSWORD, "build": {"list": "never", "render": "never"}}, "", {"private-source/proof.txt": "attachment"}),
            "custom-content-directory": ({"password": PASSWORD, "build": {"list": "never", "render": "never"}}, "", {"articles/blog/private/proof.txt": "attachment"}),
            "source-security-cascade": ({"password": PASSWORD}, "", {}),
            "config-security-cascade": ({"password": PASSWORD}, "", {}),
            "global-guard-conflict": ({"password": PASSWORD, "draft": True}, "", {}),
            "raw-media": ({"password": PASSWORD}, '<img src="/private.png">', {"static/private.png": "attachment"}),
            "css-resource": ({"password": PASSWORD}, '<div style="background:url(/private.png)">Private</div>', {"static/private.png": "attachment"}),
            "svg-resource": ({"password": PASSWORD}, '<svg><use href="/private.svg#icon"></use></svg>', {"static/private.svg": "attachment"}),
            "extensionless-file": ({"password": PASSWORD}, '[Private attachment](/private-file)', {"static/private-file": "attachment"}),
            "static-html-file": ({"password": PASSWORD}, '[Private report](/private.html)', {"static/private.html": "<!doctype html><p>PRIVATE_ATTACHMENT_7d57b8a1</p>"}),
            "body-base-url": ({"password": PASSWORD}, '<base href="/secret/"><a href="report.html">Report</a>', {"static/secret/report.html": "<!doctype html><p>PRIVATE_ATTACHMENT_7d57b8a1</p>"}),
            "svg-link": ({"password": PASSWORD}, '<svg><a xlink:href="/private.html">Report</a></svg>', {"static/private.html": "<!doctype html><p>PRIVATE_ATTACHMENT_7d57b8a1</p>"}),
            "render-segments": ({"password": PASSWORD}, '[Private report](/blog/attachment/)', {"static/blog/attachment/index.html": "<!doctype html><p>PRIVATE_ATTACHMENT_7d57b8a1</p>"}),
            "nested-build-shadow": ({"password": PASSWORD}, '[Private report](/blog/attachment/)', {"static/blog/attachment/index.html": "<!doctype html><p>PRIVATE_ATTACHMENT_7d57b8a1</p>"}),
            "multihost-file": ({"password": PASSWORD}, '[Private attachment](/private-file)', {"static/private-file": "attachment"}),
            "aliased-source": ({"password": PASSWORD, "draft": True}, "", {}),
            "public-include": ({"password": PASSWORD}, "", {}),
            "protected-json-include": ({"password": PASSWORD}, '{{< include file="/blog/snippet.json" code=true >}}', {"content/blog/snippet.json": '{"message":"PRIVATE_ATTACHMENT_7d57b8a1"}'}),
            "protected-text-include": ({"password": PASSWORD}, '{{< include file="/blog/snippet.txt" code=true >}}', {"content/blog/snippet.txt": "attachment"}),
            "encryption-service-denied": ({"password": PASSWORD}, "", {}),
            "render-error": ({"password": PASSWORD}, '{{< unavailable_shortcode >}}', {}),
            "protected-landing": ({"password": PASSWORD, "layout": "landing", "sections": [
                {"type": "markdown", "body": "PRIVATE_BODY_7d57b8a1"}]}, "", {}),
            "protected-home": ({"password": PASSWORD}, "", {}),
            "headerless-disabled-include": ({"password": PASSWORD, "draft": True}, "", {
                "content/blog/private/index.zh.md": "PRIVATE_BODY_7d57b8a1"}),
            "content-static-overlap": ({"password": PASSWORD}, "", {}),
            "content-static-file-overlap": ({"password": PASSWORD}, "", {}),
            "unmarked-default-public": ({"password": PASSWORD}, "", {
                "public/CNAME": "example.test", "public/.git": "gitdir: ../synthetic-git-worktree"}),
            "unquoted-apostrophe-link": ({"password": PASSWORD},
                '<span title=it\'s><a href="/private.html">Report</a><span title=\'end\'>End</span>',
                {"static/private.html": "PRIVATE_ATTACHMENT_7d57b8a1"}),
            "area-file-link": ({"password": PASSWORD}, '<map><area href="/private.html"></map>',
                {"static/private.html": "PRIVATE_ATTACHMENT_7d57b8a1"}),
            "ambiguous-entity-file-link": ({"password": PASSWORD}, '<a href="/probe&notit;.html">Private report</a>',
                {"static/probe&notit;.html": "PRIVATE_ATTACHMENT_7d57b8a1"}),
            "missing-pdf": ({"password": PASSWORD}, '[Private attachment](/missing.pdf)', {}),
            "local-pdf": ({"password": PASSWORD}, '[Private attachment](/private.pdf)',
                {"static/private.pdf": "attachment"}),
            "external-image": ({"password": PASSWORD}, '<img src="https://other.example/private.png">', {}),
            "external-download": ({"password": PASSWORD}, '<a href="https://other.example/file" download>File</a>', {}),
            "cross-host-pdf": ({"password": PASSWORD}, '[Private attachment](https://en.example.org/private.pdf)',
                {"static/private.pdf": "attachment"}),
        }
        for name, (params, body, resources) in failures.items():
            failed = root / name
            config = configuration(failed)
            source = failed / "content/blog/private/index.en.md"
            if name == "mounted-headless-bundle":
                config["module"] = {"mounts": [{"source": "content", "target": "content"},
                    {"source": "private-source", "target": "content/blog/private"}]}
                source = failed / "private-source/index.en.md"
            if name == "custom-content-directory":
                config["contentDir"] = "articles"
                source = failed / "articles/blog/private/index.en.md"
            if name == "multihost-file":
                for lang in ("en", "zh"):
                    config["languages"][lang]["baseURL"] = f"https://{lang}.example.org/"
                source = failed / "content/blog/private/index.zh.md"
            if name == "cross-host-pdf":
                for lang in ("en", "zh"):
                    config["languages"][lang]["baseURL"] = f"https://{lang}.example.org/"
                source = failed / "content/blog/private/index.zh.md"
            if name in {"content-static-overlap", "content-static-file-overlap"}:
                raw_source = "content" if name == "content-static-overlap" else "content/blog/private/index.en.md"
                raw_target = "static/source" if name == "content-static-overlap" else "static/source.md"
                config["module"] = {"mounts": [{"source": "content", "target": "content"},
                    {"source": raw_source, "target": raw_target}]}
            if name == "protected-home":
                source = failed / "content/_index.en.md"
                write(failed / "data/home.json", json.dumps({"sections": [
                    {"type": "markdown", "body": "PRIVATE_BODY_7d57b8a1"}]}))
            if name == "headerless-disabled-include":
                config["disableLanguages"] = ["zh"]
                article(failed / "content/blog/public.md", {"title": "Public include"},
                        '{{< include file="/blog/private/index.zh.md" code=true >}}')
            if name == "render-segments":
                config["renderSegments"] = ["private"]
                config["segments"] = {"private": {"includes": [
                    {"kind": "home"}, {"path": "/blog/private"}]}}
                article(failed / "content/blog/attachment.md", {"title": "Page outside render segment"},
                        "Public page must not make a static attachment a generated route")
            if name == "nested-build-shadow":
                article(failed / "content/blog/attachment.md", {
                    "title": "Unrendered page", "build": {"render": "link"},
                    "params": {"build": {"render": "always"}}}, "Public unrendered page body")
            if name == "aliased-source":
                config["module"] = {"mounts": [{"source": "content", "target": "content"},
                    {"source": "private-source", "target": "content/blog/first"},
                    {"source": "private-source", "target": "content/blog/second"}]}
                source = failed / "private-source/index.en.md"
                article(failed / "content/blog/first/index.zh.md", {"title": "Published translation"}, "PRIVATE_BODY_7d57b8a1")
            article(source, {"title": "Private", **params},
                    body + "\nPRIVATE_BODY_7d57b8a1")
            if name == "conflicting-translations":
                article(failed / "content/blog/private/index.zh.md",
                        {"title": "Private translation", "password": CONFLICT}, "PRIVATE_BODY_7d57b8a1")
            if name == "public-include":
                article(failed / "content/blog/public.md", {"title": "Public include"},
                        '{{< include file="/blog/private/index.en.md" code=true >}}')
            if name == "source-security-cascade":
                article(failed / "content/blog/_index.en.md",
                        {"title": "Blog", "cascade": {"password": PASSWORD}}, "")
            if name == "config-security-cascade":
                config["cascade"] = [{"password": PASSWORD, "target": {"kind": "page"}}]
            if name == "global-guard-conflict":
                config["languages"]["zh"]["params"] = {"encrypted": False}
                article(failed / "content/blog/private/index.zh.md", {"title": "Published translation"},
                        "PRIVATE_BODY_7d57b8a1_translation")
            if name == "encryption-service-denied":
                config["security"] = {"http": {"methods": ["GET"]}}
            write(failed / "hugo.json", json.dumps(config))
            for relative, content in resources.items():
                write(failed / relative, "PRIVATE_ATTACHMENT_7d57b8a1" if content == "attachment" else content)
            write(failed / "public/previous.txt", "Previously published safe content")
            if name != "unmarked-default-public":
                write(failed / "public/.oink-encrypted-output", "oink-encrypt v1\n")
            before = digest(failed / "public")
            result = build(failed)
            assert result.returncode != 0, f"unsafe build succeeded: {name}"
            assert digest(failed / "public") == before, f"failed build changed public/: {name}"
            scan_tree(failed / "public")
            if name in {"global-guard-conflict", "protected-home", "protected-landing", "headerless-disabled-include"}:
                native_output = failed / "public-native"
                assert build(failed, native=True, destination=native_output).returncode != 0
                scan_tree(native_output)
        print(f"PASS: {len(failures)} failure cases preserve previous output and redact diagnostics")

        # Forgetting the helper fails in ordinary Hugo too; inspect the partial
        # destination even though Hugo exited unsuccessfully.
        unwrapped = root / "unwrapped"
        configuration(unwrapped)
        article(unwrapped / "content/blog/private.md", {"title": "Private", "password": PASSWORD},
                "PRIVATE_BODY_7d57b8a1")
        assert build(unwrapped, native=True).returncode != 0
        scan_tree(unwrapped / "public")
        print("PASS: a direct Hugo build fails without emitting protected plaintext")

        if os.name == "nt":
            # terminate() uses TerminateProcess, not a catchable SIGTERM. It
            # cannot validate the helper's graceful cancellation contract.
            print("SKIP: graceful SIGTERM cleanup on Windows; other publication checks ran")
        else:
            interrupted = root / "interrupted"
            configuration(interrupted)
            for index in range(40):
                article(interrupted / f"content/blog/private-{index}.md",
                        {"title": f"Private {index}", "password": PASSWORD}, "PRIVATE_BODY_7d57b8a1")
            write(interrupted / "public/previous.txt", "Previously published safe content")
            write(interrupted / "public/.oink-encrypted-output", "oink-encrypt v1\n")
            before = digest(interrupted / "public")
            process = subprocess.Popen(command(interrupted), env=environment, cwd=ROOT,
                                       stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            deadline = time.monotonic() + 10
            staged = False
            while process.poll() is None and time.monotonic() < deadline:
                if any(path.is_dir() for path in interrupted.glob(".oink-encrypted-*/public")):
                    staged = True
                    break
                time.sleep(0.01)
            if not staged:
                if process.poll() is None:
                    process.terminate()
                try:
                    process.communicate(timeout=20)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.communicate()
                raise AssertionError("interrupt fixture did not reach staged output before the deadline")
            assert process.poll() is None, "interrupt fixture finished before interruption"
            process.terminate()
            stdout, stderr = process.communicate(timeout=20)
            assert process.returncode != 0
            scan_bytes((stdout + stderr).encode(), "interrupted build log")
            assert digest(interrupted / "public") == before
            assert not list(interrupted.glob(".oink-encrypted-*"))
            print("PASS: interruption removes private staging and preserves previous publication")
        if args.fixture:
            print(f"Browser fixture: {site} (passwords are synthetic test values in this checker)")


if __name__ == "__main__":
    main()
