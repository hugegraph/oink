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
            "layouts/_partials/content/shortcode-params.html",
            "layouts/_shortcodes/include.html",
        ):
            target = self.site / source
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(ROOT / source, target)
        self.write("hugo.yaml", "baseURL: https://example.test/\nparams: {encrypted: true}\nlanguages:\n"
                   "  en: {weight: 1}\n  zh: {weight: 2}\n"
                   "outputs: {home: [HTML], section: [HTML], taxonomy: [HTML], term: [HTML]}\n")
        self.write("layouts/page.html", "{{/* Only policy is rendered in this focused fixture. */}}")
        self.state_home()
        self.content_roots = [self.site / "content"]
        self.metadata_requests = 0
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
                    result = {"paths": [f["path"] for f in files], "files": files}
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

    def test_global_guard_closes_all_pages_without_authenticated_helper(self):
        self.page("blog/a.md")
        self.assertIn("ordinary Hugo must not publish protected content", self.build(False, helper=False))
        for output in (self.site / "public").rglob("*"):
            if output.is_file():
                self.assertNotIn(MARKER, output.read_text())

    def test_ordinary_site_keeps_native_build_without_source_probe(self):
        config = self.site / "hugo.yaml"
        config.write_text(config.read_text().replace("params: {encrypted: true}", "params: {encrypted: false}"))
        self.page("blog/a.md")
        self.build(helper=False)
        self.assertEqual((self.site / "public/index.html").read_text(), "false")
        self.assertEqual(self.metadata_requests, 0)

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
