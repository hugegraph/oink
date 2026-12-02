"""Hugo policy probes: invalid inputs, translation inheritance and include safety."""

from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tempfile
import threading
import unittest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "bin"))
from test_site import run_hugo_process  # noqa: E402

HUGO = os.environ.get("HUGO", "hugo")
MARKER = "OINK_ENCRYPTED_POLICY_PRIVATE_MARKER"


class EncryptedPolicy(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="oink-private-policy-")
        self.addCleanup(self.temp.cleanup)
        self.site = Path(self.temp.name)
        for source in (
            "layouts/_partials/encrypted/state.html",
            "layouts/_partials/encrypted/enabled.html",
            "layouts/_partials/encrypted/build-context.html",
            "layouts/_partials/encrypted/source-params.html",
            "layouts/_partials/encrypted/source-peers.html",
            "layouts/_partials/encrypted/source-group.html",
            "layouts/_partials/encrypted/is-page-source.html",
            "layouts/_partials/encrypted/preflight.html",
            "layouts/_partials/encrypted/check.html",
            "layouts/_partials/encrypted/has-policy.html",
            "layouts/_partials/landing/data.html",
            "layouts/_partials/landing/home-data.html",
            "layouts/_partials/content/shortcode-params.html",
            "layouts/_shortcodes/include.html",
        ):
            target = self.site / source
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(ROOT / source, target)
        self.write("hugo.yaml", "baseURL: https://example.test/\nparams: {encrypted: true}\nlanguages:\n"
                   "  en: {weight: 1}\n  zh: {weight: 2}\n"
                   "outputs: {home: [HTML], section: [HTML], taxonomy: [HTML], term: [HTML]}\n")
        self.write("layouts/page.html", '{{ if partial "encrypted/enabled.html" . }}LOCKED{{ else }}{{ .Content }}{{ end }}')
        self.state_home()
        self.content_roots = [self.site / "content"]
        self.content_suffixes = [".md", ".markdown", ".mdown", ".html", ".htm", ".adoc", ".asciidoc", ".ad", ".rst", ".org", ".pandoc", ".pdc"]
        self.configured_languages = ["en", "zh"]
        self.metadata_requests = 0
        self.preflight_requests = []
        case = self

        class Metadata(BaseHTTPRequestHandler):
            # Only metadata is stubbed. The production checker exercises the
            # actual Go encryption server, staging and publication boundaries.
            def do_POST(self):
                case.metadata_requests += 1
                if self.headers.get("X-Oink-Token") != "public-policy-fixture":
                    self.send_error(401)
                    return
                request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                files = [
                    {"path": "/" + f.relative_to(root).as_posix(), "filename": str(f), "empty": f.stat().st_size == 0}
                    for root in case.content_roots for f in sorted(root.rglob("*")) if f.is_file()
                ]
                if request.get("paths"):
                    result = {"paths": [f["path"] for f in files], "files": files,
                              "contentSuffixes": case.content_suffixes, "configuredLanguages": case.configured_languages}
                elif request.get("preflight"):
                    case.preflight_requests.append(request)
                    result = {"ok": True}
                elif request.get("source") in {f["filename"] for f in files}:
                    result = {"source": Path(request["source"]).read_text(encoding="utf-8")}
                else:
                    self.send_error(400)
                    return
                data = json.dumps(result).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Cache-Control", "no-store")
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *_):
                pass

        self.metadata = HTTPServer(("127.0.0.1", 0), Metadata)
        self.metadata_thread = threading.Thread(target=lambda: self.metadata.serve_forever(poll_interval=0.01), daemon=True)
        self.metadata_thread.start()
        self.addCleanup(self.stop_metadata)

    def stop_metadata(self):
        self.metadata.shutdown()
        self.metadata.server_close()
        self.metadata_thread.join()

    def write(self, name, text):
        target = self.site / name
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text, encoding="utf-8")

    def page(self, name, frontmatter="", body=MARKER):
        self.write("content/" + name, "---\ntitle: Public fixture\n" + frontmatter + "\n---\n" + body)

    def state_home(self, reference="/blog/a"):
        self.write("layouts/home.html", '{{ with site.GetPage "' + reference + '" }}'
                   '{{ (partial "encrypted/state.html" .).enabled }}{{ end }}')

    def build(self, succeeds=True, helper=True):
        env = dict(os.environ)
        for key in ("HUGO_OINK_ENCRYPT_URL", "HUGO_OINK_ENCRYPT_TOKEN"):
            env.pop(key, None)
        if helper:
            endpoint = "http://127.0.0.1:" + str(self.metadata.server_port) + "/encrypt"
            env.update(HUGO_OINK_ENCRYPT_URL=endpoint, HUGO_OINK_ENCRYPT_TOKEN="public-policy-fixture",
                       HUGO_SECURITY_HTTP_URLS="^" + re.escape(endpoint) + "$")
        result = run_hugo_process([HUGO, "--source", str(self.site)], capture_output=True, text=True, env=env)
        log = result.stdout + result.stderr
        self.assertEqual(result.returncode == 0, succeeds, log)
        self.assertNotIn(MARKER, log)
        return log

    def test_invalid_falsy_inputs_do_not_become_public(self):
        for value in (
            "password: false", "password: 0", "password: null", "password: [demo]",
            "password_env: false", "password_env: 0", 'password_env: ""',
            'encrypted: "true"', "encrypted: 0", "encrypted: null",
        ):
            with self.subTest(value=value):
                self.page("blog/a.md", value)
                self.assertIn("missing password or conflicting translation configuration", self.build(False))

    def test_only_empty_or_omitted_password_stays_public(self):
        for frontmatter, protected in (
            ('password: ""', False), ("message: Public hint", False),
            ('password: "demo"', True), ("password_env: OINK_TEST_PASSWORD", True),
        ):
            with self.subTest(frontmatter=frontmatter):
                self.page("blog/a.md", frontmatter)
                self.build()
                self.assertEqual((self.site / "public/index.html").read_text(), str(protected).lower())

    def test_translations_inherit_and_conflicts_fail_closed(self):
        self.page("blog/a.md", "password: demo")
        for frontmatter, succeeds in (
            ("", True), ('password: ""', True), ("encrypted: false", False),
            ("password: different", False), ("password_env: OINK_OTHER_PASSWORD", False),
        ):
            with self.subTest(frontmatter=frontmatter):
                self.page("blog/a.zh.md", frontmatter)
                self.build(succeeds)
                if succeeds:
                    self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")

    def test_non_rendered_translation_still_protects_visible_peer(self):
        self.page("blog/a.md", "password: demo\nbuild: {render: never}")
        self.page("blog/a.zh.md")
        self.build()
        self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")

    def test_unbuilt_translations_still_protect_visible_peer(self):
        self.page("blog/a.zh.md")
        for excluded in ("draft: true", "date: 2999-01-01", "expiryDate: 2000-01-01"):
            with self.subTest(excluded=excluded):
                self.page("blog/a.md", "password: demo\n" + excluded)
                self.build()
                self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")

    def test_unbuilt_translation_conflicts_fail_closed(self):
        self.page("blog/a.md", "password: demo\ndraft: true")
        for policy in ("password: different", "encrypted: false", "password_env: OINK_OTHER_PASSWORD"):
            with self.subTest(policy=policy):
                self.page("blog/a.zh.md", policy)
                self.build(False)

    def test_unbuilt_translation_frontmatter_formats(self):
        self.page("blog/a.zh.md")
        for frontmatter in (
            '+++\ntitle="fixture"\npassword="秘密 demo"\ndraft=true\n+++\n',
            '{"title":"fixture","password":"秘密 {demo} \\\"", "draft":true}\n',
            '---\ntitle: fixture\nparams:\n  password: demo\ndraft: true\n---\n',
        ):
            with self.subTest(frontmatter=frontmatter):
                self.write("content/blog/a.md", frontmatter + MARKER)
                self.build()
                self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")

    def test_unbuilt_translation_uses_native_frontmatter_boundaries(self):
        self.page("blog/a.zh.md")
        for frontmatter in (
            '---password: demo\ndraft: true\n---\n',
            '+++password="demo"\ndraft=true\n+++\n',
            '---\ndescription: |\n  public\n  ---\npassword: demo\ndraft: true\n---\n',
            '---\r\ndescription: |\r\n  public\r\n  ---\r\npassword: demo\r\ndraft: true\r\n---\r\n',
            '---\npassword: demo\ndraft: true\n---remaining body\n',
        ):
            with self.subTest(frontmatter=frontmatter):
                self.write("content/blog/a.md", frontmatter + MARKER)
                self.build()
                self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")
                self.assertNotIn(MARKER, (self.site / "public/zh/blog/a/index.html").read_text())

    def test_org_frontmatter_in_markdown_fails_closed(self):
        self.page("blog/a.zh.md")
        self.write("content/blog/a.md", "#+PASSWORD: demo\n#+DRAFT: true\n" + MARKER)
        self.assertIn("cannot verify source policy", self.build(False))
        for output in (self.site / "public").rglob("*.html"):
            self.assertNotIn(MARKER, output.read_text())

    def test_unbuilt_translation_all_hugo_page_extensions(self):
        self.page("blog/a.zh.md")
        with (self.site / "hugo.yaml").open("a") as config:
            config.write("security: {allowContent: ['.*']}\n")
        for extension in ("md", "markdown", "mdown", "html", "htm", "adoc", "asciidoc", "ad", "rst", "org", "pandoc", "pdc"):
            with self.subTest(extension=extension):
                source = self.site / ("content/blog/a." + extension)
                self.page("blog/a." + extension, "password: demo\ndraft: true")
                self.build()
                self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")
                self.assertNotIn(MARKER, (self.site / "public/zh/blog/a/index.html").read_text())
                source.unlink()

    def custom_content_suffix(self):
        with (self.site / "hugo.yaml").open("a") as config:
            config.write("mediaTypes: {text/markdown: {suffixes: [md, markdown, mdown, privmd]}}\n")
        self.content_suffixes.append(".privmd")

    def test_unbuilt_custom_content_suffix_still_protects_peer(self):
        self.custom_content_suffix()
        self.page("blog/a.privmd", "password: demo\ndraft: true")
        self.page("blog/a.zh.md")
        self.build()
        self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")
        self.assertNotIn(MARKER, (self.site / "public/zh/blog/a/index.html").read_text())

    def test_unbuilt_native_source_identifiers_still_protect_peer(self):
        for original, translation, reference in (
            ("blog/private.EN.md", "blog/private.zh.md", "/blog/private"),
            ("blog/private._language_en_.md", "blog/private.zh.md", "/blog/private"),
            ("blog/My Post.en.md", "blog/my-post.zh.md", "/blog/my-post"),
            ("My Folder/Private.en.md", "my-folder/private.zh.md", "/my-folder/private"),
            ("blog/private.en.extra.md", "blog/private.zh.md", "/blog/private"),
            ("blog/private._version_v1.2_.en.md", "blog/private.zh.md", "/blog/private"),
            ("blog/private.en.md", "blog/private/index.zh.md", "/blog/private"),
        ):
            with self.subTest(original=original):
                self.page(original, "password: demo\ndraft: true")
                self.page(translation)
                self.state_home(reference)
                self.build()
                self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")
                self.assertNotIn(MARKER, (self.site / ("public/zh" + reference + "/index.html")).read_text())
                (self.site / ("content/" + original)).unlink()
                (self.site / ("content/" + translation)).unlink()

    def test_disabled_language_source_still_protects_active_peer(self):
        with (self.site / "hugo.yaml").open("a") as config:
            config.write("defaultContentLanguage: zh\ndisableLanguages: [en]\n")
        self.page("blog/a.en.md", "password: demo")
        self.page("blog/a.zh.md")
        self.build()
        self.assertEqual((self.site / "public/index.html").read_text(), "true")
        self.assertNotIn(MARKER, (self.site / "public/blog/a/index.html").read_text())

    def test_source_group_matches_native_page_paths(self):
        names = ["p0.unknown.parts.en.md", "p1.en.unknown.md", "p2.en.zh.md",
                 "p3.en._custom_.zh.md", "p4._version_v1.2_.en.md", "p5._custom.en.part_.md",
                 "p6._language_en_.md", "p7.EN.md", "P8 My Page.en.md", "p9..en.md",
                 "p10.baseof.en.md", "p11._language_en_.unknown.md", "_custom.en.part_.md"]
        for name in names:
            self.page("oracle/" + name, body="PUBLIC")
        self.write("layouts/home.html", '{{ $values := slice }}{{ range site.RegularPages }}'
                   '{{ $group := partial "encrypted/source-group.html" (dict "path" .File.Path "languages" (slice "en" "zh")) }}'
                   '{{ $values = $values | append (dict "file" .File.Path "native" .Path "group" $group) }}'
                   '{{ end }}{{ $values | jsonify | safeHTML }}')
        self.build()
        rows = json.loads((self.site / "public/index.html").read_text()) + json.loads((self.site / "public/zh/index.html").read_text())
        self.assertEqual(len(rows), len(names))
        for row in rows:
            with self.subTest(file=row["file"]):
                self.assertEqual(row["group"], row["native"])

    def test_non_string_translation_key_never_loses_source_policy(self):
        self.page("blog/a.md", "password: demo\ndraft: true\ntranslationKey: 0")
        self.page("translated/a.zh.md", 'translationKey: "0"')
        self.state_home("/translated/a")
        self.assertIn("cannot verify source policy", self.build(False))
        for output in (self.site / "public").rglob("*.html"):
            self.assertNotIn(MARKER, output.read_text())

    def test_preflight_checks_custom_content_suffix_metadata(self):
        self.custom_content_suffix()
        self.page("blog/a.privmd", "draft: true\ncascade: {password: demo}")
        self.write("layouts/home.html", '{{ partialCached "encrypted/preflight.html" . "preflight" }}HOME')
        self.assertIn("security settings in cascade", self.build(False))

    def test_unbuilt_explicit_translation_key_in_another_directory(self):
        self.page("translated/a.zh.md", "translationKey: shared")
        self.state_home("/translated/a")
        for excluded in ("draft: true", "date: 2999-01-01", "expiryDate: 2000-01-01"):
            with self.subTest(excluded=excluded):
                self.page("blog/elsewhere.md", "password: demo\ntranslationKey: shared\n" + excluded)
                self.build()
                self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")

    def test_public_translation_key_tolerates_unrelated_empty_sources(self):
        self.page("blog/a.md", "translationKey: public")
        self.page("blog/a.zh.md", "translationKey: public")
        for filename, body in (("empty.md", ""), ("space.md", " \n\t"), ("header.md", "---\n---\n")):
            self.write("content/unrelated/" + filename, body)
        self.build()
        self.assertEqual((self.site / "public/zh/index.html").read_text(), "false")

    def test_unbuilt_peer_in_external_content_directory(self):
        outside = tempfile.TemporaryDirectory(prefix="oink-policy-content-")
        self.addCleanup(outside.cleanup)
        content = Path(outside.name)
        (content / "blog").mkdir()
        (content / "blog/a.md").write_text("---\npassword: demo\ndraft: true\n---\n" + MARKER)
        (content / "blog/a.zh.md").write_text("---\ntitle: public metadata\n---\n" + MARKER)
        self.content_roots = [content]
        with (self.site / "hugo.yaml").open("a") as config:
            config.write("contentDir: " + outside.name + "\n")
        self.build()
        self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")

    def test_translation_key_uses_native_top_level_metadata(self):
        self.write("layouts/home.html", '{{ with site.GetPage "/blog/translated" }}'
                   '{{ .TranslationKey }}|{{ (partial "encrypted/state.html" .).enabled }}{{ end }}')
        for visible, private, expected in (
            ("translationKey: shared\nparams: {translationKey: shadow}", "translationKey: shared", "shared"),
            ("translationKey: shared", "translationKey: shared\nparams: {translationKey: shadow}", "shared"),
            ("params: {translationKey: shadow}", "translationKey: /blog/translated", "/blog/translated"),
            ("", "translationKey: /blog/translated", "/blog/translated"),
        ):
            with self.subTest(visible=visible, private=private):
                self.page("private/a.en.md", "draft: true\npassword: demo\n" + private)
                self.page("blog/translated.zh.md", visible)
                self.build()
                self.assertEqual((self.site / "public/zh/index.html").read_text(), expected + "|true")
                for output in (self.site / "public").rglob("*.html"):
                    self.assertNotIn(MARKER, output.read_text())

    def test_global_guard_closes_all_pages_without_authenticated_helper(self):
        self.page("blog/a.md")
        self.assertIn("ordinary Hugo must not publish protected content", self.build(False, helper=False))
        for output in (self.site / "public").rglob("*"):
            if output.is_file():
                self.assertNotIn(MARKER, output.read_text())

    def test_preflight_records_real_page_routes_and_multihost_roots(self):
        for name, policy in (("ordinary", ""), ("unlisted", "build: {list: never, render: always}"),
                             ("never", "build: {render: never}"), ("link", "build: {render: link}"),
                             ("headless/index", "headless: true"), ("excluded", "draft: true")):
            for language in ("", ".zh"):
                self.page(name + language + ".md", policy, body="PUBLIC")
        self.write("layouts/home.html", '{{ partialCached "encrypted/preflight.html" . "preflight" }}HOME')
        self.write("layouts/page.print.html", "PRINT")
        for multihost in (False, True):
            with self.subTest(multihost=multihost):
                config = ("baseURL: https://example.test/base/\nparams: {encrypted: true}\nlanguages:\n"
                          "  en: {weight: 1" + (", baseURL: 'https://example.test/base/'" if multihost else "") + "}\n"
                          "  zh: {weight: 2" + (", baseURL: 'https://zh.example.test/site/'" if multihost else "") + "}\n"
                          "outputs: {home: [HTML], page: [HTML, Print], section: [HTML], taxonomy: [HTML], term: [HTML]}\n"
                          "outputFormats: {Print: {mediaType: text/html, baseName: index, path: _print, isHTML: false}}\n")
                self.write("hugo.yaml", config)
                self.build()
                request = self.preflight_requests[-1]
                self.assertTrue(request["required"])
                self.assertEqual(len(request["sites"]), 2)
                for site in request["sites"]:
                    self.assertEqual(site["publishDir"], ("zh" if "zh.example" in site["baseURL"] else "en") if multihost else "")
                    self.assertTrue(any("/_print/" not in route and route.endswith("/ordinary/") for route in site["routes"]))
                    self.assertTrue(any("/_print/" not in route and route.endswith("/unlisted/") for route in site["routes"]))
                    self.assertTrue(any("/_print/" in route and route.endswith("/ordinary/") for route in site["routes"]))
                    self.assertTrue(any("/_print/" in route and route.endswith("/unlisted/") for route in site["routes"]))
                    self.assertFalse(any(re.search(r"/(?:never|link|headless|excluded)/", route) for route in site["routes"]))
                    self.assertTrue(all(route.startswith("/site/" if "zh.example" in site["baseURL"] else "/base/") for route in site["routes"]))

    def test_ordinary_site_keeps_native_build_without_source_probe(self):
        config = self.site / "hugo.yaml"
        config.write_text(config.read_text().replace("params: {encrypted: true}", "params: {encrypted: false}"))
        self.page("blog/a.md")
        self.build(helper=False)
        self.assertEqual((self.site / "public/index.html").read_text(), "false")
        self.assertIn(MARKER, (self.site / "public/blog/a/index.html").read_text())
        self.assertEqual(self.metadata_requests, 0)

    def test_protected_landing_and_home_data_fail_without_rendering_sections(self):
        for home in (False, True):
            with self.subTest(home=home):
                if home:
                    self.page("_index.md", "password: demo")
                    self.write("data/home.json", json.dumps({"sections": [{"type": "markdown", "body": MARKER}]}))
                    self.write("layouts/home.html", '{{ partial "landing/home-data.html" . | jsonify }}')
                else:
                    self.page("blog/a.md", "password: demo\nlayout: landing\nsections: [{type: markdown, body: " + MARKER + "}]")
                    self.write("layouts/home.html", '{{ with site.GetPage "/blog/a" }}{{ partial "landing/data.html" . | jsonify }}{{ end }}')
                self.assertIn("home and Landing layouts are unsupported", self.build(False))
                for output in (self.site / "public").rglob("*.html"):
                    self.assertNotIn(MARKER, output.read_text())

    def test_preflight_rejects_nested_build_policy_shadow(self):
        self.write("layouts/home.html", '{{ partialCached "encrypted/preflight.html" . "preflight" }}HOME')
        for name in ("build", "_build"):
            with self.subTest(name=name):
                self.page("ghost.md", "build: {render: link}\nparams: {" + name + ": {render: always}}")
                self.write("static/ghost/index.html", "SYNTHETIC_STATIC_ATTACHMENT")
                self.assertIn("nested build/_build settings are unsupported", self.build(False))

    def test_global_guard_language_conflict_never_opens_a_translation(self):
        config = self.site / "hugo.yaml"
        config.write_text(config.read_text().replace("zh: {weight: 2}", "zh: {weight: 2, params: {encrypted: false}}"))
        self.page("blog/a.md")
        self.page("blog/a.zh.md")
        self.assertIn("params.encrypted must be true for every language", self.build(False, helper=False))
        for output in (self.site / "public").rglob("*.html"):
            self.assertNotIn(MARKER, output.read_text())

    def test_explicit_translation_key_with_different_paths_and_headless_peer(self):
        self.page("blog/a.md", "password: demo\ntranslationKey: shared\nbuild: {render: never}")
        self.page("blog/translated.zh.md", "translationKey: shared")
        self.state_home("/blog/translated")
        self.build()
        self.assertEqual((self.site / "public/zh/index.html").read_text(), "true")

    def include_home(self, reference):
        self.write("layouts/home.html", '{{ with site.GetPage "/blog/public" }}{{ .Content }}{{ end }}')
        # These stubs isolate source policy. The full theme checker owns
        # code highlighting, markup rendering and component registration.
        self.write("layouts/_partials/content/render-block.html", "{{ return (.content | safeHTML) }}")
        self.write("layouts/_partials/content/shortcode-ordinal.html", "{{ return 1 }}")
        self.write("layouts/_partials/content/register-derived.html", '{{ return "" }}')
        self.page("blog/public.md", body='{{< include file="' + reference + '" >}}')

    def test_include_rejects_protected_hidden_headless_and_unpublished_pages(self):
        self.include_home("/blog/target.md")
        for policy in (
            "password: demo", "password: demo\nbuild: {list: never, render: always}",
            "password: demo\nbuild: {render: never}", "password: demo\ndraft: true",
        ):
            with self.subTest(policy=policy):
                self.page("blog/target.md", policy)
                self.assertIn("protected or unpublished page sources cannot be included", self.build(False))

    def test_include_checks_actual_translation_file(self):
        self.include_home("/blog/target.zh.md")
        self.page("blog/target.md", "password: demo")
        self.page("blog/target.zh.md")
        self.assertIn("protected or unpublished page sources cannot be included", self.build(False))

    def test_plain_hugo_include_inherits_published_translation_protection(self):
        config = self.site / "hugo.yaml"
        config.write_text(config.read_text().replace("params: {encrypted: true}", "params: {encrypted: false}"))
        self.include_home("/blog/target.en.md")
        self.page("blog/target.en.md", "draft: true")
        self.page("blog/target.zh.md", "password: demo")
        self.assertIn("protected or unpublished page sources cannot be included", self.build(False, helper=False))
        self.assertEqual(self.metadata_requests, 0)
        for output in (self.site / "public").rglob("*.html"):
            self.assertNotIn(MARKER, output.read_text())

    def test_include_rejects_all_unpublished_page_formats(self):
        for extension in ("pandoc", "pdc", "ad", "asciidoc"):
            with self.subTest(extension=extension):
                self.include_home("/blog/target." + extension)
                self.page("blog/target." + extension, "password: demo\ndraft: true")
                self.assertIn("protected or unpublished page sources cannot be included", self.build(False))
                (self.site / ("content/blog/target." + extension)).unlink()

    def test_include_rejects_headerless_disabled_page_sources(self):
        with (self.site / "hugo.yaml").open("a") as config:
            config.write("disableLanguages: [zh]\n")
        self.page("blog/target.en.md", "draft: true\npassword: demo")
        for extension in ("md", "privmd"):
            with self.subTest(extension=extension):
                if extension == "privmd":
                    self.custom_content_suffix()
                self.include_home("/blog/target.zh." + extension)
                self.write("content/blog/target.zh." + extension, MARKER)
                self.assertIn("protected or unpublished page sources cannot be included", self.build(False))
                for output in (self.site / "public").rglob("*.html"):
                    self.assertNotIn(MARKER, output.read_text())
                (self.site / ("content/blog/target.zh." + extension)).unlink()

    def test_include_rejects_native_frontmatter_opening_forms(self):
        self.include_home("/blog/target.md")
        for frontmatter in ('---password: demo\ndraft: true\n---\n',
                            '+++password="demo"\ndraft=true\n+++\n',
                            '#+PASSWORD: demo\n#+DRAFT: true\n'):
            with self.subTest(frontmatter=frontmatter):
                self.write("content/blog/target.md", frontmatter + MARKER)
                self.assertIn("protected or unpublished page sources cannot be included", self.build(False))

    def test_plain_hugo_include_rejects_unresolved_custom_source(self):
        self.custom_content_suffix()
        config = self.site / "hugo.yaml"
        config.write_text(config.read_text().replace("params: {encrypted: true}", "params: {encrypted: false}"))
        password = "synthetic-include-password-89d4"
        for filename, bom in (("target.privmd", ""), ("target.privmd", "\ufeff"), ("target.md", "\ufeff")):
            with self.subTest(filename=filename, bom=bool(bom)):
                self.include_home("/blog/" + filename)
                self.write("content/blog/" + filename, bom + "---\npassword: " + password + "\ndraft: true\n---\n" + MARKER)
                log = self.build(False, helper=False)
                self.assertIn("protected or unpublished page sources cannot be included", log)
                self.assertNotIn(password, log)
                for output in (self.site / "public").rglob("*"):
                    if output.is_file():
                        self.assertNotIn(MARKER, output.read_text())
                        self.assertNotIn(password, output.read_text())
                (self.site / ("content/blog/" + filename)).unlink()

    def test_ordinary_site_keeps_unpublished_and_json_content_includes(self):
        config = self.site / "hugo.yaml"
        original = config.read_text()
        for setting in ("", "params: {encrypted: false}"):
            config.write_text(original.replace("params: {encrypted: true}", setting))
            for filename, source in (("target.md", "---\ndraft: true\n---\nPUBLIC_UNPUBLISHED_INCLUDE"),
                                     ("snippet.json", '{"message":"PUBLIC_CONTENT_JSON"}'),
                                     ("empty.md", '+++\ndraft=true\npassword=""\n+++\nPUBLIC_EMPTY_PASSWORD'),
                                     ("message.md", '{"draft":true,"message":"prompt"}\nPUBLIC_MESSAGE_ONLY'),
                                     ("opt-out.md", "---\ndraft: true\nencrypted: false\n---\nPUBLIC_ENCRYPTED_FALSE")):
                with self.subTest(setting=setting, filename=filename):
                    self.include_home("/blog/" + filename)
                    self.write("content/blog/" + filename, source)
                    self.build(helper=False)
                    self.assertIn(source, (self.site / "public/index.html").read_text())
                    self.assertEqual(self.metadata_requests, 0)
                    (self.site / ("content/blog/" + filename)).unlink()

    def test_include_keeps_non_json_brace_prefixed_snippets(self):
        config = self.site / "hugo.yaml"
        original = config.read_text()
        for encrypted in (False, True):
            config.write_text(original.replace("params: {encrypted: true}",
                                              "params: {encrypted: " + str(encrypted).lower() + "}"))
            for source in ('{{< callout >}}public shortcode example{{< /callout >}}',
                           '{ function example() { return "public"; } }'):
                with self.subTest(encrypted=encrypted, source=source):
                    self.include_home("/blog/snippet.txt")
                    self.write("content/blog/snippet.txt", source)
                    self.build(helper=encrypted)
                    self.assertIn(source, (self.site / "public/index.html").read_text())

    def test_plain_hugo_include_rejects_invalid_and_conflicting_policies(self):
        config = self.site / "hugo.yaml"
        config.write_text(config.read_text().replace("params: {encrypted: true}", "params: {encrypted: false}"))
        self.include_home("/blog/target.md")
        for policy in ({"password": None}, {"password": False}, {"password_env": ""},
                       {"encrypted": "false"}, {"encrypted": True},
                       {"password": "one", "params": {"password": "two"}},
                       {"password": "", "params": {"encrypted": True}},
                       {"cascade": {"password": "synthetic-cascade-secret-472de"}}):
            with self.subTest(policy=policy):
                self.write("content/blog/target.md", json.dumps(dict(policy, draft=True)) + "\n" + MARKER)
                log = self.build(False, helper=False)
                self.assertIn("protected or unpublished page sources cannot be included", log)
                self.assertNotIn("synthetic-cascade-secret-472de", log)
                self.assertEqual(self.metadata_requests, 0)
                for output in (self.site / "public").rglob("*.html"):
                    self.assertNotIn(MARKER, output.read_text())
                    self.assertNotIn("synthetic-cascade-secret-472de", output.read_text())

    def test_invalid_or_unready_site_rejects_unresolved_header_include(self):
        config = self.site / "hugo.yaml"
        original = config.read_text()
        for setting, helper in (("params: {encrypted: true}", False),
                                ('params: {encrypted: "true"}', False)):
            with self.subTest(setting=setting):
                config.write_text(original.replace("params: {encrypted: true}", setting))
                self.include_home("/blog/snippet.json")
                self.write("content/blog/snippet.json", json.dumps({"message": MARKER}))
                self.assertIn("protected or unpublished page sources cannot be included", self.build(False, helper=helper))
                for output in (self.site / "public").rglob("*.html"):
                    self.assertNotIn(MARKER, output.read_text())

    def test_encrypted_site_keeps_public_content_json_include(self):
        self.include_home("/blog/snippet.json")
        self.write("content/blog/snippet.json", '{"message":"PUBLIC_GUARDED_JSON"}')
        self.build()
        self.assertIn("PUBLIC_GUARDED_JSON", (self.site / "public/index.html").read_text())

    def test_encrypted_page_rejects_unresolved_content_inputs(self):
        for filename, body in (("snippet.json", json.dumps({"message": MARKER})),
                               ("snippet.txt", MARKER)):
            with self.subTest(filename=filename):
                reference = "/blog/" + filename
                self.include_home(reference)
                self.page("blog/public.md", "password: demo", body='{{< include file="' + reference + '" >}}')
                self.write("content/blog/" + filename, body)
                self.assertIn("protected or unpublished page sources cannot be included", self.build(False))
                for output in (self.site / "public").rglob("*.html"):
                    self.assertNotIn(MARKER, output.read_text())
                (self.site / ("content/blog/" + filename)).unlink()

    def test_encrypted_site_rejects_password_in_content_json_include(self):
        self.include_home("/blog/snippet.json")
        password = "synthetic-json-password-74a85"
        for prefix in ("", "\ufeff", "\u00a0"):
            with self.subTest(prefix=prefix):
                self.write("content/blog/snippet.json", prefix + json.dumps({"password": password, "message": MARKER}))
                log = self.build(False)
                self.assertIn("protected or unpublished page sources cannot be included", log)
                self.assertNotIn(password, log)
                # Native Hugo may already have copied static resources into a
                # failed directory. The real helper owns isolated publication.
                for output in (self.site / "public").rglob("*.html"):
                    self.assertNotIn(MARKER, output.read_text())
                    self.assertNotIn(password, output.read_text())

    def test_encrypted_site_rejects_json_configured_as_page_source(self):
        with (self.site / "hugo.yaml").open("a") as config:
            config.write("mediaTypes: {text/markdown: {suffixes: [md, markdown, mdown, json]}}\n")
        self.content_suffixes.append(".json")
        self.include_home("/blog/snippet.json")
        self.write("content/blog/snippet.json", '{"draft":true,"message":"prompt"}\n' + MARKER)
        self.assertIn("protected or unpublished page sources cannot be included", self.build(False))
        for output in (self.site / "public").rglob("*.html"):
            self.assertNotIn(MARKER, output.read_text())

    def test_include_keeps_assets_and_page_resource_json_snippets(self):
        self.write("assets/example.json", '{"message":"PUBLIC_ASSET_JSON"}')
        self.include_home("example.json")
        self.build()
        self.assertIn("PUBLIC_ASSET_JSON", (self.site / "public/index.html").read_text())
        (self.site / "content/blog/public.md").unlink()
        self.page("blog/public/index.md", body='{{< include file="example.json" >}}')
        self.write("content/blog/public/example.json", '{"message":"PUBLIC_RESOURCE_JSON"}')
        self.build()
        self.assertIn("PUBLIC_RESOURCE_JSON", (self.site / "public/index.html").read_text())

    def test_include_rejects_protected_leaf_bundle_child(self):
        self.include_home("target.md")
        (self.site / "content/blog/public.md").unlink()
        self.page("blog/public/index.md", body='{{< include file="target.md" >}}')
        self.page("blog/public/target.md", "password: demo")
        self.assertIn("protected or unpublished page sources cannot be included", self.build(False))

    def test_include_keeps_public_pages_and_plain_snippets(self):
        self.page("blog/target.md", body="PUBLIC_PAGE")
        self.include_home("/blog/target.md")
        self.build()
        self.assertIn("PUBLIC_PAGE", (self.site / "public/index.html").read_text())
        self.write("content/blog/snippet.txt", "PUBLIC_SNIPPET")
        self.include_home("/blog/snippet.txt")
        self.build()
        self.assertIn("PUBLIC_SNIPPET", (self.site / "public/index.html").read_text())


if __name__ == "__main__":
    unittest.main()
