package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const testPassword = "OINK-TEST-PASSWORD-秘密-🔐"
const testPlaintext = "<p>OINK-PRIVATE-MARKER-中文-🚀</p>"

func decryptEnvelope(t *testing.T, p envelope, password string) ([]byte, error) {
	t.Helper()
	decode := func(value string) []byte {
		b, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	key, err := pbkdf2.Key(sha256.New, password, decode(p.Salt), p.Iterations, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, decode(p.IV), decode(p.Ciphertext), []byte(additionalData))
}

func TestSealCrossLanguageVector(t *testing.T) {
	// Independently generated with the PoC and browser Web Crypto. Fixed test
	// entropy is deliberately restricted to this public, deterministic vector.
	entropy := make([]byte, 28)
	for i := range 16 {
		entropy[i] = byte(i)
	}
	for i := range 12 {
		entropy[16+i] = byte(i)
	}
	p, err := seal("<p>秘密 🔐</p>", "demo", bytes.NewReader(entropy))
	if err != nil {
		t.Fatal(err)
	}
	want := envelope{1, 600000, "AAECAwQFBgcICQoLDA0ODw==", "AAECAwQFBgcICQoL", "rnCmKO2G/CXsxWR/PHJD5qodVsSYjThZYnAFaiZ8dKL/yw=="}
	if p != want {
		t.Fatalf("cross-language vector differs: %#v", p)
	}
	plain, err := decryptEnvelope(t, p, "demo")
	if err != nil || string(plain) != "<p>秘密 🔐</p>" {
		t.Fatalf("Unicode round trip: %q %v", plain, err)
	}
	if _, err = decryptEnvelope(t, p, "wrong"); err == nil {
		t.Fatal("wrong password accepted")
	}
	b, _ := base64.StdEncoding.DecodeString(p.Ciphertext)
	b[0] ^= 1
	p.Ciphertext = base64.StdEncoding.EncodeToString(b)
	if _, err = decryptEnvelope(t, p, "demo"); err == nil {
		t.Fatal("altered ciphertext accepted")
	}
}

func TestSealIndependentEntropyAndFailures(t *testing.T) {
	one, err := seal(testPlaintext, testPassword, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	two, err := seal(testPlaintext, testPassword, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if one.Salt == two.Salt || one.IV == two.IV || one.Ciphertext == two.Ciphertext {
		t.Fatal("independent operations reused entropy")
	}
	for _, n := range []int{0, 15, 16, 27} {
		p, err := seal(testPlaintext, testPassword, bytes.NewReader(make([]byte, n)))
		if err == nil || p != (envelope{}) {
			t.Fatalf("short entropy (%d) did not fail without ciphertext", n)
		}
		if strings.Contains(err.Error(), testPassword) || strings.Contains(err.Error(), testPlaintext) {
			t.Fatal("secret-bearing entropy error")
		}
	}
}

func TestNISTAES256GCM(t *testing.T) {
	block, _ := aes.NewCipher(make([]byte, 32))
	gcm, _ := cipher.NewGCM(block)
	if got := fmt.Sprintf("%x", gcm.Seal(nil, make([]byte, 12), nil, nil)); got != "530f8afbc74536b9a963b4f1c4cb738b" {
		t.Fatal(got)
	}
}

func TestBodyResourcePolicy(t *testing.T) {
	for _, content := range []string{
		`<h2 id="local">Title</h2><a href="#local">heading</a>`,
		`<pre><code>&lt;img src="example.png"&gt;</code></pre>`,
		`<a href="/guide/">Page</a><a href="https://example.org/guide.html">Page</a>`,
		`<a title='href="private.pdf"' href="/guide/">Attribute example</a>`,
		`<span style="color: red">Text</span><svg><path d="M 0 0 L 1 1"/></svg>`,
		`<span title=it's>Unquoted apostrophe</span><a title="> and <" href="/guide/">Page</a>`,
		`<a href="/guide/" href="private.pdf">First duplicate attribute wins</a>`,
	} {
		if _, err := checkBody(content); err != nil {
			t.Errorf("ordinary content rejected: %s: %v", content, err)
		}
	}
	for _, content := range []string{
		`<img src="private.png">`, `<video poster="p.png"></video>`,
		`<iframe srcdoc="private"></iframe>`, `<script src="private.js"></script>`,
		`<img/src="private.png">`,
		`<svg><filter><feImage href="private.png"/></filter></svg>`,
		`<base href="/secret/"><a href="report.html">file</a>`,
		`<BASE/href="/secret/"><a href="report.html">file</a>`,
		`<svg><a xlink:href="/private.html">file</a></svg>`,
		`<svg><a XLINK:HREF="/private.html">file</a></svg>`,
		`<a download href="/opaque">file</a>`, `<area download href="/opaque">`,
		`<a/download href="private.html">file</a>`,
		`<svg><use href="private.svg#shape"/></svg>`,
		`<div style="background-image:url('private.png')">Text</div>`,
		`<div/style="background-image:url(private.png)">Text</div>`,
		`<style>@import 'private.css';</style>`, `<table background="private.png"></table>`,
	} {
		if _, err := checkBody(content); err == nil {
			t.Errorf("unprotected resource accepted: %s", content)
		}
	}
}

func serviceRequest(e *encryptor, method, endpoint, token, contentType, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, endpoint, strings.NewReader(body))
	r.Header.Set("X-Oink-Token", token)
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, r)
	return w
}

func TestServiceAuthenticationAndRequestValidation(t *testing.T) {
	for _, tc := range []struct{ method, endpoint, token string }{
		{"GET", "/encrypt", "token"}, {"POST", "/other", "token"},
		{"POST", "/encrypt", ""}, {"POST", "/encrypt", "wrong"},
	} {
		e := &encryptor{token: "token"}
		w := serviceRequest(e, tc.method, tc.endpoint, tc.token, "application/json", `{}`)
		if w.Code != http.StatusUnauthorized || e.failure != "" || e.count != 0 {
			t.Fatalf("unauthenticated request altered build: %#v", tc)
		}
		if w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("cross-origin encryption service enabled")
		}
	}
	t.Setenv("OINK_TEST_MISSING", "")
	for _, tc := range []struct{ name, contentType, body string }{
		{"content-type", "text/plain", `{}`}, {"malformed", "application/json", `{`},
		{"unknown-field", "application/json", `{"password":"demo","unknown":true}`},
		{"trailing-json", "application/json", `{"password":"demo"}{}`},
		{"oversize", "application/json", `{"password":"demo","content":"` + strings.Repeat("x", maxBody) + `"}`},
		{"missing-secret", "application/json", `{"passwordEnv":"OINK_TEST_MISSING"}`},
		{"conflicting-sources", "application/json", `{"password":"demo","passwordEnv":"OINK_TEST_MISSING"}`},
		{"invalid-env-name", "application/json", `{"passwordEnv":"bad-name"}`},
		{"empty-password", "application/json", `{"password":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &encryptor{token: "token"}
			w := serviceRequest(e, "POST", "/encrypt", "token", tc.contentType, tc.body)
			if w.Code != http.StatusBadRequest || e.failure == "" || e.count != 0 {
				t.Fatalf("invalid request accepted (%d): %s", w.Code, w.Body.String())
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("response can be cached")
			}
		})
	}
}

func TestServiceSecretAndNoPlaintextResponse(t *testing.T) {
	t.Setenv("OINK_TEST_PASSWORD", testPassword)
	for _, req := range []encryptRequest{
		{Path: "/post/", Password: testPassword, Content: testPlaintext},
		{Path: "/post/", PasswordEnv: "OINK_TEST_PASSWORD", Content: testPlaintext},
	} {
		e := &encryptor{token: "token"}
		body, _ := json.Marshal(req)
		w := serviceRequest(e, "POST", "/encrypt", "token", "application/json", string(body))
		if w.Code != http.StatusOK || e.count != 1 || e.failure != "" {
			t.Fatal(w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), testPlaintext) || strings.Contains(w.Body.String(), testPassword) {
			t.Fatal("plaintext or password in response")
		}
		var p envelope
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		plain, err := decryptEnvelope(t, p, testPassword)
		if err != nil || string(plain) != testPlaintext {
			t.Fatal("service protocol differs", err)
		}
	}
}

func TestValidationOnlyAndPreflight(t *testing.T) {
	t.Setenv("OINK_TEST_PASSWORD", testPassword)
	previous := rand.Reader
	// Validation must not perform a KDF or consume crypto entropy.
	rand.Reader = bytes.NewReader(nil)
	t.Cleanup(func() { rand.Reader = previous })
	e := &encryptor{token: "token"}
	e.paths = []string{"/blog/entry.md"}
	e.files = []sourceFile{{Path: "/blog/entry.md", Filename: "/private-source/blog/entry.md"}}
	e.suffixes = []string{".md", ".privmd"}
	e.languages = []string{"en", "zh"}
	paths := serviceRequest(e, "POST", "/encrypt", "token", "application/json", `{"paths":true}`)
	if paths.Code != http.StatusOK || !strings.Contains(paths.Body.String(), "/blog/entry.md") || e.count != 0 || e.checked {
		t.Fatal("source-name lookup changed validation/encryption state")
	}
	var sources struct {
		Paths     []string     `json:"paths"`
		Files     []sourceFile `json:"files"`
		Suffixes  []string     `json:"contentSuffixes"`
		Languages []string     `json:"configuredLanguages"`
	}
	if err := json.Unmarshal(paths.Body.Bytes(), &sources); err != nil || !reflect.DeepEqual(sources.Paths, e.paths) || !reflect.DeepEqual(sources.Files, e.files) || !reflect.DeepEqual(sources.Suffixes, e.suffixes) || !reflect.DeepEqual(sources.Languages, e.languages) {
		t.Fatal("native header lookup did not receive exact metadata-only source names", err)
	}
	if strings.Contains(paths.Body.String(), testPassword) || strings.Contains(paths.Body.String(), testPlaintext) {
		t.Fatal("source metadata exposed protected values")
	}
	for _, req := range []encryptRequest{{Preflight: true, Required: true, Sites: []publicationSite{{BaseURL: "https://example.test/", Routes: []string{"/"}}}}, {Validate: true, PasswordEnv: "OINK_TEST_PASSWORD"}} {
		body, _ := json.Marshal(req)
		w := serviceRequest(e, "POST", "/encrypt", "token", "application/json", string(body))
		if w.Code != http.StatusOK || w.Body.String() != `{"valid":true}` || e.count != 0 || e.failure != "" {
			t.Fatal("preflight/validation did not remain metadata-only", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), testPassword) {
			t.Fatal("validation returned password")
		}
	}
	if !e.checked {
		t.Fatal("full-site preflight not recorded")
	}
	for _, body := range []string{`{"preflight":true}`, `{"preflight":true,"required":false}`, `{"preflight":true,"required":true}`, `{"preflight":true,"required":true,"sites":[{"baseURL":"https://example.test/","publishDir":"../outside"}]}`} {
		unarmed := &encryptor{token: "token"}
		response := serviceRequest(unarmed, "POST", "/encrypt", "token", "application/json", body)
		if response.Code != http.StatusBadRequest || unarmed.checked || unarmed.failure == "" || unarmed.count != 0 {
			t.Fatal("unarmed site passed whole-site safety gate", response.Code, response.Body.String())
		}
	}
	t.Setenv("OINK_TEST_PASSWORD", "")
	w := serviceRequest(e, "POST", "/encrypt", "token", "application/json", `{"validate":true,"passwordEnv":"OINK_TEST_PASSWORD"}`)
	if w.Code != http.StatusBadRequest || e.failure == "" || e.count != 0 {
		t.Fatal("missing CI secret passed validation-only gate")
	}
}

func TestMountedSourceMetadata(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "excluded.zh.md")
	content := "---\npassword: " + testPassword + "\ndraft: true\n---\n" + testPlaintext
	if err := os.WriteFile(filename, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	e := &encryptor{token: "token", sources: map[string]string{filename: "/blog/excluded.zh.md"}}
	body, _ := json.Marshal(encryptRequest{Source: filename})
	response := serviceRequest(e, "POST", "/encrypt", "token", "application/json", string(body))
	var result struct {
		Source string `json:"source"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Source != content {
		t.Fatal("Hugo's native decoder did not receive the exact catalogued source")
	}
	if e.checked || e.count != 0 || e.failure != "" {
		t.Fatal("metadata read changed build/encryption state")
	}
	if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("private source metadata can be cached or read cross-origin")
	}
}

func TestMountedSourceMetadataAccessControl(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "not-mounted.md")
	if err := os.WriteFile(filename, []byte(testPassword+testPlaintext), 0600); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(encryptRequest{Source: filename})
	for _, token := range []string{"", "wrong", "token"} {
		e := &encryptor{token: "token", sources: map[string]string{}}
		response := serviceRequest(e, "POST", "/encrypt", token, "application/json", string(body))
		want := http.StatusUnauthorized
		if token == "token" {
			want = http.StatusBadRequest
		}
		if response.Code != want || e.checked || e.count != 0 {
			t.Fatal("uncatalogued source was accessible", response.Code)
		}
		if strings.Contains(response.Body.String(), testPassword) || strings.Contains(response.Body.String(), testPlaintext) {
			t.Fatal("source authorization failure exposed protected values")
		}
		if response.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("private source metadata enabled cross-origin reads")
		}
	}
}

func TestPublishedLocalLinks(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		filename := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("download", "private extensionless attachment")
	write("post/download", "private extensionless attachment")
	write("index.html", "<!doctype html><html><body>Public home</body></html>")
	write("post/index.html", "<!doctype html><html><body>Public page</body></html>")
	write("guide/index.html", "<!doctype html><html><body>Public page</body></html>")
	write("flat", "<!doctype html><html><body>Extensionless HTML page</body></html>")
	write("report.html", "<!doctype html><html><body>Private HTML attachment</body></html>")
	write("report/index.html", "<!doctype html><html><body>Private directory-index attachment</body></html>")
	base := "https://example.test/project/"
	page := "/project/post/"
	sites, err := publicationTargets([]publicationSite{
		{BaseURL: base, Routes: []string{"/project/", "/project/post/", "/project/guide/"}},
		// The second locale shares BaseURL and must extend, not replace, routes.
		{BaseURL: base, Routes: []string{"/project/flat"}},
		{BaseURL: "https://root.test/", Routes: []string{"/"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, href := range []string{"../download", "download?token=x#part", "/project/download", "https://example.test/project/download", "https://EXAMPLE.TEST/project/download", "https://example.test:443/project/download", "%64ownload", "../../project/download", "../report.html", "../report/index.html", "../report/", "../report", "private.pdf", "private%2Epdf", "file.zip?token=x"} {
		if err := checkPublishedLinks(root, []publicationLink{{href, page, base}}, sites); err == nil {
			t.Errorf("static attachment accepted: %s", href)
		}
	}
	for _, href := range []string{"../guide/", "../guide/index.html", "../flat", "#local", "?mode=read", "../missing", "https://other.test/download", "mailto:person@example.test", "/outside-project/download", "/project/", "/project", "https://root.test/"} {
		if err := checkPublishedLinks(root, []publicationLink{{href, page, base}}, sites); err != nil {
			t.Errorf("normal/nonpublished link rejected: %s: %v", href, err)
		}
	}
	if err := checkPublishedLinks(root, []publicationLink{{"/", "/post/", "https://root.test/"}}, sites); err != nil {
		t.Fatal("root homepage link rejected", err)
	}
	if runtime.GOOS == "windows" {
		for _, href := range []string{`..%5C..%5C..%5Coutside`, `/project/C:/private`, `/project/CON`} {
			if err := checkPublishedLinks(root, []publicationLink{{href, page, base}}, sites); err == nil {
				t.Errorf("unsafe Windows path accepted: %s", href)
			}
		}
	}
}

func TestPublishedMultihostLinks(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"en/index.html", "fr/index.html", "fr/guide/index.html", "fr/download", "fr/report.html", "fr/report/index.html"} {
		filename := filepath.Join(root, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, []byte("<!doctype html><html>Content, public only when a Hugo page route</html>"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	sites, err := publicationTargets([]publicationSite{
		{BaseURL: "https://en.test/base/", PublishDir: "en", Routes: []string{"/base/"}},
		{BaseURL: "https://fr.test/site/", PublishDir: "fr", Routes: []string{"/site/", "/site/guide/"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, href := range []string{"/site/download", "/site/report.html", "/site/report/"} {
		for _, link := range []publicationLink{{href, "/site/post/", "https://fr.test/site/"}, {"https://fr.test" + href, "/base/post/", "https://en.test/base/"}} {
			if err := checkPublishedLinks(root, []publicationLink{link}, sites); err == nil {
				t.Error("multihost attachment accepted", link.href)
			}
		}
	}
	for _, link := range []publicationLink{{"/site/", "/site/post/", "https://fr.test/site/"}, {"/site/guide/", "/site/post/", "https://fr.test/site/"}, {"https://fr.test/site/guide/index.html", "/base/post/", "https://en.test/base/"}, {"/base/", "/base/post/", "https://en.test/base/"}} {
		if err := checkPublishedLinks(root, []publicationLink{link}, sites); err != nil {
			t.Error("multihost page rejected", link.href, err)
		}
	}
}

func TestPublicationRoutesRejectUnsafeMetadata(t *testing.T) {
	for _, sites := range [][]publicationSite{
		nil,
		{{BaseURL: "relative"}},
		{{BaseURL: "https://example.test/", PublishDir: "../outside"}},
		{{BaseURL: "https://example.test/", PublishDir: "/absolute"}},
		{{BaseURL: "https://example.test/", PublishDir: `..\outside`}},
		{{BaseURL: "https://example.test/sub/", Routes: []string{"/outside/"}}},
		{{BaseURL: "https://example.test/", Routes: []string{"https://other.test/"}}},
		{{BaseURL: "https://example.test/", Routes: []string{`/foo%5Cbar`}}},
		{{BaseURL: "https://example.test/", Routes: []string{"/foo%00bar"}}},
		{{BaseURL: "https://example.test/", PublishDir: "en"}, {BaseURL: "https://example.test/", PublishDir: "fr"}},
	} {
		if _, err := publicationTargets(sites); err == nil {
			t.Errorf("unsafe publication metadata accepted: %#v", sites)
		}
	}
}

func TestReviewBodyLinksReachPublicationAudit(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secret.html"), []byte("private static HTML"), 0600); err != nil {
		t.Fatal(err)
	}
	sites, err := publicationTargets([]publicationSite{{BaseURL: "https://example.test/", Routes: []string{"/guide/"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{
		`<span title=it's>Text<a href="/secret.html">attachment</a><span title=end'>`,
		`<map><area href="/secret.html"></map>`,
		`<a 'href="/guide/" href="/secret.html">attachment</a>`,
		`<a title=">" href="/secret.html">attachment</a>`,
	} {
		e := &encryptor{token: "token"}
		body, _ := json.Marshal(encryptRequest{Path: "/post/", BaseURL: "https://example.test/", Password: "demo", Content: content})
		w := serviceRequest(e, "POST", "/encrypt", "token", "application/json", string(body))
		if w.Code == http.StatusOK && checkPublishedLinks(root, e.links, sites) == nil {
			t.Errorf("HTML attachment bypassed publication audit: %s", content)
		}
	}
}

func TestReviewExternalWebLinks(t *testing.T) {
	for _, content := range []string{
		`<a href="https://github.com/hugegraph/oink/blob/main/README.md">Source</a>`,
		`<a href="https://external.test/public.php">Public page</a>`,
	} {
		if _, err := checkBody(content); err != nil {
			t.Error("external page rejected by file extension", err)
		}
	}
}

func TestBodyLinkCollection(t *testing.T) {
	// A title/data-href cannot mask the real href; '>' inside a quoted value
	// cannot terminate a tag. Both anchor types use this one parsing result.
	links, err := checkBody(`<span title=it's>Text</span><a title=">" href="private.pdf">A</a><a data-href="/guide/" href="private%2Epdf">B</a><a title='href="/guide/"' href="file.zip?token=x">C</a><area href="/opaque">`)
	if err != nil || !reflect.DeepEqual(links, []string{"private.pdf", "private%2Epdf", "file.zip?token=x", "/opaque"}) {
		t.Fatal("body links were hidden by surrounding attributes", links, err)
	}
}

func TestAmbiguousAttributeEntityCannotHideAttachment(t *testing.T) {
	root := t.TempDir()
	// A browser preserves this unknown named entity in attribute context.
	// html.UnescapeString uses text context and decodes only its &not prefix.
	if err := os.WriteFile(filepath.Join(root, "probe&notit;.html"), []byte("private static HTML"), 0600); err != nil {
		t.Fatal(err)
	}
	sites, err := publicationTargets([]publicationSite{{BaseURL: "https://example.test/", Routes: []string{"/"}}})
	if err != nil {
		t.Fatal(err)
	}
	links, err := checkBody(`<a href="/probe&notit;.html">link</a>`)
	if err != nil {
		return
	}
	t.Logf("Go attribute interpretation: %q", links)
	for _, href := range links {
		if err := checkPublishedLinks(root, []publicationLink{{href, "/post/", "https://example.test/"}}, sites); err != nil {
			return
		}
	}
	t.Fatal("text-context entity decoding hid the browser's static attachment target")
}

func TestCompleteAttributeEntitiesPreserveLinks(t *testing.T) {
	links, err := checkBody(`<a href="/guide/?a=1&amp;b=2">A</a><a href="/&#103;uide/">B</a><a href="/&#x67;uide/">C</a><a href="/symbol&notin;.html">D</a><a href="/literal&amp;notit;.html">E</a>`)
	if err != nil || !reflect.DeepEqual(links, []string{"/guide/?a=1&b=2", "/guide/", "/guide/", "/symbol∉.html", "/literal&notit;.html"}) {
		t.Fatal("complete entities no longer match HTML attributes", links, err)
	}
}

func TestReviewHostlessPublicationLinks(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "guide"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "guide", "index.html"), []byte("public page"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"/", "/sub/"} {
		sites, err := publicationTargets([]publicationSite{{BaseURL: base, Routes: []string{base, base + "guide/"}}})
		if err != nil {
			t.Error("root-relative Hugo baseURL rejected", base, err)
			continue
		}
		for _, href := range []string{"../guide/", "https://external.test/README.md", "https://external.test/public.php"} {
			if err := checkPublishedLinks(root, []publicationLink{{href, base + "post/", base}}, sites); err != nil {
				t.Error("ordinary link rejected", base, href, err)
			}
		}
		if err := checkPublishedLinks(root, []publicationLink{{"../missing.pdf", base + "post/", base}}, sites); err == nil {
			t.Error("missing local attachment accepted", base)
		}
	}
}

func TestReviewContentStaticMountOverlap(t *testing.T) {
	src, _, args := buildFixture(t)
	if err := os.MkdirAll(filepath.Join(src, "content", "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "content", "nested", "secret.md"), []byte(testPlaintext), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "static"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
	for _, test := range []struct {
		content, static string
		overlap         bool
	}{
		{"content", "content", true}, {"content", ".", true},
		{"content", "content/nested", true}, {"content/nested", "content", true},
		{"content/nested/secret.md", "content/nested/secret.md", true},
		{"content", "content/nested/secret.md", true}, {"content", "static", false},
	} {
		// Separate module records and both orders catch cross-module aliases too.
		for _, reverse := range []bool{false, true} {
			content, _ := json.Marshal(map[string]any{"dir": src, "mounts": []map[string]string{{"source": test.content, "target": "content"}}})
			static, _ := json.Marshal(map[string]any{"dir": src, "mounts": []map[string]string{{"source": test.static, "target": "static/source"}}})
			if reverse {
				content, static = static, content
			}
			t.Setenv("OINK_TEST_MOUNTS", string(content)+"\n"+string(static))
			_, err := contentPaths(context.Background(), args[3], src, t.TempDir(), filepath.Join(t.TempDir(), "publish"), nil, nil, nil, nil)
			if (err != nil) != test.overlap {
				t.Errorf("content %s/static %s/reverse %v: %v", test.content, test.static, reverse, err)
			}
		}
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(src, "static-alias")
		if err := os.Symlink(filepath.Join(src, "content"), alias); err != nil {
			t.Fatal(err)
		}
		mounts, _ := json.Marshal(map[string]any{"dir": src, "mounts": []map[string]string{{"source": "content", "target": "content"}, {"source": alias, "target": "static/source"}}})
		t.Setenv("OINK_TEST_MOUNTS", string(mounts))
		if _, err := contentPaths(context.Background(), args[3], src, t.TempDir(), filepath.Join(t.TempDir(), "publish"), nil, nil, nil, nil); err == nil {
			t.Fatal("static symlink exposed a content mount")
		}
	}
}

func TestReviewUnmarkedDefaultDestination(t *testing.T) {
	src, dest, args := buildFixture(t)
	_ = os.Remove(filepath.Join(dest, ".oink-encrypted-output"))
	for _, name := range []string{"CNAME", ".git"} {
		if err := os.WriteFile(filepath.Join(dest, name), []byte("existing user file"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
	if err := build(context.Background(), args, io.Discard); err == nil {
		t.Fatal("nonempty unmarked source/public was replaced")
	}
	assertPrevious(t, src, dest)
	for _, name := range []string{"CNAME", ".git"} {
		data, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(data) != "existing user file" {
			t.Error("unmarked destination changed", name, err)
		}
	}
}

func TestDiagnosticRedactionAndBound(t *testing.T) {
	b := &privateLog{}
	input := bytes.Repeat([]byte(testPlaintext+testPassword), maxBody/len(testPlaintext+testPassword)+2)
	n, err := b.Write(input)
	if err != nil || n != len(input) || len(b.data) != maxBody || !b.truncated {
		t.Fatal("private diagnostics were not bounded")
	}
	message := safeFailure(b.data)
	if strings.Contains(message, testPlaintext) || strings.Contains(message, testPassword) {
		t.Fatal("diagnostics exposed a secret")
	}
}

func TestBuildArgumentGuards(t *testing.T) {
	for _, args := range [][]string{
		{"--destination=x"}, {"-dx"}, {"--source", "x"}, {"-sx"},
		{"--cacheDir=x"}, {"--resourceDir=x"}, {"--watch"}, {"-w"},
		{"server"}, {"--renderToMemory"}, {"--renderStaticToDisk"}, {"--panicOnWarning"},
		{"--renderSegments", "private"}, {"--renderSegments=private"},
		{"new", "content", "changed.md"}, {"--minify", "mod", "get"},
	} {
		if validHugoArgs(args) == nil {
			t.Errorf("unsafe Hugo arguments accepted: %q", args)
		}
	}
	for _, args := range [][]string{{}, {"--minify", "--gc"}, {"--environment", "production", "--config", "hugo.yaml"}} {
		if err := validHugoArgs(args); err != nil {
			t.Errorf("ordinary build args rejected: %q: %v", args, err)
		}
	}
}

// TestMain reuses the test executable as a controlled Hugo child. This makes
// interruption/publication tests independent of shells and installed Hugo.
func TestMain(m *testing.M) {
	if mode := os.Getenv("OINK_ENCRYPT_TEST_HELPER"); mode != "" {
		os.Exit(fakeHugo(mode))
	}
	os.Exit(m.Run())
}

func fakeHugo(mode string) int {
	argValue := func(name string) string {
		for i, arg := range os.Args[1:] {
			if arg == name && i+2 < len(os.Args) {
				return os.Args[i+2]
			}
		}
		return ""
	}
	if len(os.Args) > 2 && os.Args[1] == "config" && os.Args[2] == "mounts" {
		if os.Getenv("HUGO_DISABLELANGUAGES") != "" {
			return 21
		}
		if mode == "mounts-large" {
			fmt.Print("{}", strings.Repeat(" ", maxBody))
			return 0
		}
		if mode == "mounts-fail" {
			fmt.Fprintln(os.Stderr, testPlaintext, testPassword)
			return 17
		}
		if raw := os.Getenv("OINK_TEST_MOUNTS"); raw != "" {
			fmt.Print(raw)
			return 0
		}
		json.NewEncoder(os.Stdout).Encode(map[string]any{"dir": argValue("--source"), "mounts": []map[string]string{{"source": "content", "target": "content"}}})
		return 0
	}
	if len(os.Args) > 1 && os.Args[1] == "config" {
		if !slices.Contains(os.Args, "--printZero") {
			return 22
		}
		switch mode {
		case "config-fail":
			fmt.Fprintln(os.Stderr, testPlaintext, testPassword)
			return 20
		case "config-large":
			fmt.Print("{}", strings.Repeat(" ", maxBody))
		case "config-unarmed":
			fmt.Print(`{}`)
		case "config-string-flag":
			fmt.Print(`{"params":{"encrypted":"true"}}`)
		case "config-language-unarmed":
			if argValue("--lang") == "zh" {
				fmt.Print(`{"params":{"encrypted":false}}`)
			} else {
				fakeConfiguration(map[string]any{"defaultcontentlanguage": "en", "languages": map[string]any{"en": map[string]any{}, "zh": map[string]any{}}})
			}
		case "config-content-language":
			extra := "privmd"
			if argValue("--lang") == "fr" {
				extra = "frmd"
			}
			fakeConfiguration(map[string]any{
				"defaultcontentlanguage": "en", "languages": map[string]any{"en": map[string]any{}, "fr": map[string]any{}},
				"mediatypes": map[string]any{"text/markdown": map[string]any{"suffixes": []string{"md", extra}}, "text/html": map[string]any{"suffixes": []string{"html", "htm"}}},
			})
		case "config-content-invalid":
			fakeConfiguration(map[string]any{"mediatypes": nil})
		case "config-language-direct-disabled":
			fakeConfiguration(map[string]any{"languages": map[string]any{"en": map[string]any{}, "fr": map[string]any{"disabled": true}}})
		case "config-language-zeroes":
			if os.Getenv("HUGO_DISABLELANGUAGES") != "" && argValue("--lang") == "en" {
				return 30 // Assert the helper's later metadata-query environment.
			}
			fakeConfiguration(map[string]any{"defaultcontentlanguage": "zh", "languages": map[string]any{"en": map[string]any{"disabled": os.Getenv("HUGO_DISABLELANGUAGES") != ""}, "zh": map[string]any{}}})
		case "config-language-undeclared-disabled":
			if argValue("--lang") == "en" {
				return 24 // An undeclared disabled suffix is not a selectable site.
			}
			fakeConfiguration(map[string]any{"defaultcontentlanguage": "zh", "languages": map[string]any{"zh": map[string]any{}}})
		case "config-language-case":
			if argValue("--lang") == "zh-TW" || argValue("--lang") == "pt-br" {
				return 25 // Keep native selectors; normalize only the catalog values.
			}
			fakeConfiguration(map[string]any{"defaultcontentlanguage": "EN", "languages": map[string]any{"en": map[string]any{}, "pt-BR": map[string]any{}}})
		case "config-language-invalid":
			fakeConfiguration(map[string]any{"languages": nil})
		case "config-disabled-language-invalid":
			fakeConfiguration(map[string]any{"disablelanguages": []any{false}})
		case "config-render-segments":
			fakeConfiguration(map[string]any{"rendersegments": []string{"private"}})
		case "config-render-segments-language":
			segments := []string{}
			if argValue("--lang") == "fr" {
				segments = []string{"private"}
			}
			fakeConfiguration(map[string]any{"rendersegments": segments, "languages": map[string]any{"en": map[string]any{}, "fr": map[string]any{}}})
		case "config-cascade-top":
			json.NewEncoder(os.Stdout).Encode(map[string]any{"params": map[string]any{"encrypted": true}, "cascade": []any{map[string]any{"password": testPassword}}})
		case "config-cascade-params":
			json.NewEncoder(os.Stdout).Encode(map[string]any{"params": map[string]any{"encrypted": true}, "cascade": []any{map[string]any{"params": map[string]any{"password_env": "OINK_TEST_PASSWORD"}}}})
		case "config-cascade-opaque":
			// Hugo's actual compiled cascade JSON loses its private fields.
			fmt.Print(`{"params":{"encrypted":true},"cascade":{}}`)
		case "config-cascade-presentation":
			fmt.Print(`{"params":{"encrypted":true},"cascade":{"title":"Public presentation setting"}}`)
		case "config-cascade-null":
			fakeConfiguration(map[string]any{"cascade": nil})
		default:
			fakeConfiguration(nil)
		}
		return 0
	}
	dest := argValue("--destination")
	if dest == "" {
		return 11
	}
	if want := os.Getenv("OINK_TEST_EXPECT_DISABLED"); want != "" && os.Getenv("HUGO_DISABLELANGUAGES") != want {
		return 23
	}
	endpoint := os.Getenv("HUGO_OINK_ENCRYPT_URL")
	allow, err := regexp.Compile(os.Getenv("HUGO_SECURITY_HTTP_URLS"))
	if err != nil || !allow.MatchString(endpoint) || allow.MatchString("https://example.test/") || allow.MatchString(endpoint+"/other") {
		return 18
	}
	if mode != "no-preflight" {
		if _, err := fakePost(encryptRequest{Preflight: true, Required: mode != "no-required", Sites: []publicationSite{{BaseURL: "https://example.test/", Routes: []string{"/"}}}}); err != nil {
			return 19
		}
	}
	if mode == "symlink" {
		if err := os.Symlink(os.Getenv("OINK_TEST_LINK_TARGET"), dest); err != nil {
			return 12
		}
		return 0
	}
	if err := os.MkdirAll(dest, 0755); err != nil {
		return 13
	}
	if mutation := os.Getenv("OINK_TEST_DEST_MUTATION"); mutation != "" {
		actual := os.Getenv("OINK_TEST_MUTATION_DEST")
		switch mutation {
		case "filled", "marker-replaced":
			if err := os.WriteFile(filepath.Join(actual, "external.txt"), []byte("external write during build"), 0600); err != nil {
				return 25
			}
			if mutation == "marker-replaced" {
				if err := os.WriteFile(filepath.Join(actual, ".oink-encrypted-output"), []byte("changed by another writer"), 0600); err != nil {
					return 26
				}
			}
		case "file", "symlink":
			if err := os.Remove(actual); err != nil {
				return 27
			}
			if mutation == "file" {
				if err := os.WriteFile(actual, []byte("external write during build"), 0600); err != nil {
					return 28
				}
			} else if err := os.Symlink(os.Getenv("OINK_TEST_LINK_TARGET"), actual); err != nil {
				return 29
			}
		}
	}
	if mode == "interrupt" {
		os.WriteFile(filepath.Join(dest, "unpublished.txt"), []byte(testPlaintext), 0600)
		os.WriteFile(os.Getenv("OINK_TEST_READY"), []byte("ready"), 0600)
		time.Sleep(5 * time.Minute)
		return 0
	}
	if mode == "fail" {
		os.WriteFile(filepath.Join(dest, "unpublished.txt"), []byte(testPlaintext), 0600)
		fmt.Fprintln(os.Stderr, testPlaintext, testPassword)
		return 9
	}
	password := testPassword
	if mode == "missing" {
		password = ""
	}
	content := testPlaintext
	if mode == "attachment" {
		content += `<a href="download">attachment</a>`
		os.MkdirAll(filepath.Join(dest, "post"), 0755)
		os.WriteFile(filepath.Join(dest, "post", "download"), []byte("private text attachment: "+testPlaintext), 0600)
	}
	ciphertext, err := fakePost(encryptRequest{Path: "/post/", BaseURL: "https://example.test/", Password: password, Content: content})
	if err != nil {
		return 14
	}
	if err := os.WriteFile(filepath.Join(dest, "index.html"), ciphertext, 0600); err != nil {
		return 16
	}
	return 0 // Deliberately ignores HTTP errors: wrapper must still fail closed.
}

func fakeConfiguration(overrides map[string]any) {
	config := map[string]any{
		"params":                 map[string]any{"encrypted": true},
		"defaultcontentlanguage": "en",
		"languages":              map[string]any{"en": map[string]any{}},
		"cascade":                nil,
		"disablelanguages":       []string{},
		"rendersegments":         []string{},
		"contenttypes":           map[string]any{"text/markdown": map[string]any{}, "text/html": map[string]any{}},
		"mediatypes":             map[string]any{"text/markdown": map[string]any{"suffixes": []string{"md", "markdown", "mdown"}}, "text/html": map[string]any{"suffixes": []string{"html", "htm"}}},
	}
	if disabled := os.Getenv("HUGO_DISABLELANGUAGES"); disabled != "" {
		config["disablelanguages"] = []string{disabled}
	}
	if segments := os.Getenv("HUGO_RENDERSEGMENTS"); segments != "" {
		config["rendersegments"] = []string{segments}
	}
	for name, value := range overrides {
		config[name] = value
	}
	if languages, ok := config["languages"].(map[string]any); ok {
		for _, value := range languages {
			if settings, ok := value.(map[string]any); ok {
				if _, exists := settings["disabled"]; !exists {
					settings["disabled"] = false // Hugo --printZero retains zero-valued language entries.
				}
			}
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(config)
}

func fakePost(req encryptRequest) ([]byte, error) {
	body, _ := json.Marshal(req)
	r, _ := http.NewRequest("POST", os.Getenv("HUGO_OINK_ENCRYPT_URL"), bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Oink-Token", os.Getenv("HUGO_OINK_ENCRYPT_TOKEN"))
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}
	resp, err := client.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

func buildFixture(t *testing.T) (string, string, []string) {
	t.Helper()
	src, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(src, "public")
	if err := os.Mkdir(dest, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "previous.txt"), []byte("previous output"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, ".oink-encrypted-output"), []byte(publicationMarker), 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return src, dest, []string{"--source", src, "--hugo", exe}
}

func assertPrevious(t *testing.T, src, dest string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dest, "previous.txt"))
	if err != nil || string(b) != "previous output" {
		t.Fatal("previous publication changed", err)
	}
	matches, err := filepath.Glob(filepath.Join(src, ".oink-encrypted-*"))
	if err != nil || len(matches) != 0 {
		t.Fatal("private intermediate directories remain", matches, err)
	}
}

func TestBuildFailureAndSecretFailurePreservePublication(t *testing.T) {
	for _, mode := range []string{"fail", "missing", "no-preflight", "no-required", "attachment", "mounts-fail", "mounts-large", "config-fail", "config-large", "config-unarmed", "config-string-flag", "config-language-unarmed", "config-language-direct-disabled", "config-language-invalid", "config-disabled-language-invalid", "config-content-invalid", "config-render-segments", "config-render-segments-language", "config-cascade-top", "config-cascade-params", "config-cascade-opaque", "config-cascade-presentation"} {
		t.Run(mode, func(t *testing.T) {
			src, dest, args := buildFixture(t)
			t.Setenv("OINK_ENCRYPT_TEST_HELPER", mode)
			var log bytes.Buffer
			err := build(context.Background(), args, &log)
			if err == nil {
				t.Fatal("failed build published")
			}
			if strings.Contains(log.String()+err.Error(), testPlaintext) || strings.Contains(log.String()+err.Error(), testPassword) {
				t.Fatal("public log leaked source")
			}
			assertPrevious(t, src, dest)
		})
	}
}

func TestBuildEntropyFailurePreservesPublication(t *testing.T) {
	src, dest, args := buildFixture(t)
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
	previous := rand.Reader
	rand.Reader = bytes.NewReader(nil)
	t.Cleanup(func() { rand.Reader = previous })
	if err := build(context.Background(), args, io.Discard); err == nil {
		t.Fatal("build proceeded without secure token entropy")
	}
	assertPrevious(t, src, dest)
}

func TestContentMountEnumeration(t *testing.T) {
	src, dest, _ := buildFixture(t)
	private := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
	root := filepath.Join(src, "private-notes")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "entry.md"), []byte(testPlaintext), 0000); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "entry.zh.md"), []byte(testPlaintext), 0000); err != nil {
		t.Fatal(err)
	}
	module := func(mounts []map[string]string) string {
		b, _ := json.Marshal(map[string]any{"dir": src, "mounts": mounts})
		return string(b)
	}
	valid := module([]map[string]string{{"source": "private-notes", "target": "content/blog"}})
	t.Setenv("OINK_TEST_MOUNTS", valid+"\n"+valid)
	files := map[string]string{}
	paths, err := contentPaths(context.Background(), exe, src, private, dest, nil, files, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(paths, []string{"/blog/entry.md", "/blog/entry.zh.md"}) {
		t.Fatalf("custom mount/dedup paths: %q", paths)
	}
	if len(files) != 2 || files[filepath.Join(root, "entry.md")] != "/blog/entry.md" || files[filepath.Join(root, "entry.zh.md")] != "/blog/entry.zh.md" {
		t.Fatalf("source-name metadata differs: %v", files)
	}
	// A physical filename cannot silently overwrite the policy of another
	// logical mount, including when the caller does not request the file map.
	aliased := module([]map[string]string{{"source": "private-notes", "target": "content/other"}})
	for _, catalog := range []map[string]string{nil, {}} {
		t.Setenv("OINK_TEST_MOUNTS", valid+"\n"+aliased)
		if _, err := contentPaths(context.Background(), exe, src, private, dest, nil, catalog, nil, nil); err == nil {
			t.Error("one physical source was accepted under two logical content paths")
		}
	}
	t.Setenv("OINK_TEST_MOUNTS", valid)
	for _, target := range []string{root, filepath.Join(root, "nested")} {
		if _, err := contentPaths(context.Background(), exe, src, private, target, nil, nil, nil, nil); err == nil {
			t.Fatal("custom source mount destination accepted")
		}
	}
	t.Setenv("OINK_TEST_MOUNTS", module([]map[string]string{{"source": "private-notes/entry.md", "target": "content/single.md"}}))
	paths, err = contentPaths(context.Background(), exe, src, private, dest, nil, nil, nil, nil)
	if err != nil || !reflect.DeepEqual(paths, []string{"/single.md"}) {
		t.Fatalf("single-file mount: %q %v", paths, err)
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(src, "aliased-static")
		if err := os.Symlink(root, alias); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OINK_TEST_MOUNTS", module([]map[string]string{{"source": "aliased-static", "target": "static"}}))
		if _, err := contentPaths(context.Background(), exe, src, private, root, nil, nil, nil, nil); err == nil {
			t.Fatal("destination overlaps symlinked custom static mount")
		}
		parentAlias := filepath.Join(t.TempDir(), "source-alias")
		if err := os.Symlink(src, parentAlias); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OINK_TEST_MOUNTS", module([]map[string]string{{"source": filepath.Join(parentAlias, "private-notes"), "target": "static"}}))
		if _, err := contentPaths(context.Background(), exe, src, private, root, nil, nil, nil, nil); err == nil {
			t.Fatal("destination overlaps a source mount through an ancestor symlink")
		}
		t.Setenv("OINK_TEST_MOUNTS", module([]map[string]string{{"source": "aliased-static", "target": "content"}}))
		if _, err := contentPaths(context.Background(), exe, src, private, dest, nil, nil, nil, nil); err == nil {
			t.Fatal("content symlink accepted")
		}
	}
}

func TestResolvedContentSuffixes(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		mode string
		want map[string]bool
	}{
		{"success", map[string]bool{".md": true, ".markdown": true, ".mdown": true, ".html": true, ".htm": true}},
		{"config-content-language", map[string]bool{".md": true, ".privmd": true, ".frmd": true, ".html": true, ".htm": true}},
	} {
		t.Setenv("OINK_ENCRYPT_TEST_HELPER", test.mode)
		got := map[string]bool{}
		if err := checkConfiguration(context.Background(), exe, []string{"config", "mounts"}, got, nil); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("resolved suffixes for %s: %v", test.mode, got)
		}
	}
}

func TestConfiguredLanguagesIncludeZeroValuedEntries(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HUGO_DISABLELANGUAGES", "en")
	for _, test := range []struct {
		mode string
		want map[string]bool
	}{
		{"config-language-zeroes", map[string]bool{"en": true, "zh": true}},
		{"config-language-undeclared-disabled", map[string]bool{"en": true, "zh": true}},
		// --printZero emits null for an unconfigured cascade, not compiled {}.
		{"config-cascade-null", map[string]bool{"en": true}},
	} {
		t.Setenv("OINK_ENCRYPT_TEST_HELPER", test.mode)
		got := map[string]bool{}
		if err := checkConfiguration(context.Background(), exe, []string{"config", "mounts"}, nil, got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("configured languages for %s: %v", test.mode, got)
		}
	}
	if os.Getenv("HUGO_DISABLELANGUAGES") != "en" {
		t.Fatal("metadata lookup changed the caller's publication configuration")
	}
}

func TestConfiguredLanguageCaseMatchesSourceCatalog(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "config-language-case")
	t.Setenv("HUGO_DISABLELANGUAGES", "zh-TW")
	got := map[string]bool{}
	if err := checkConfiguration(context.Background(), exe, []string{"config", "mounts"}, nil, got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]bool{"en": true, "pt-br": true, "zh-tw": true}) {
		t.Error("source catalog language casing differs", got)
	}
	if os.Getenv("HUGO_DISABLELANGUAGES") != "zh-TW" {
		t.Fatal("metadata changed native publication configuration")
	}
}

func TestDisabledLanguageInspectionDoesNotEnablePublication(t *testing.T) {
	_, _, args := buildFixture(t)
	t.Setenv("HUGO_DISABLELANGUAGES", "en")
	t.Setenv("OINK_TEST_EXPECT_DISABLED", "en")
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "config-language-zeroes")
	// The fake native metadata commands require the override to be empty;
	// its build command requires the original value. These are distinct phases.
	if err := build(context.Background(), args, io.Discard); err != nil {
		t.Fatal("metadata inspection changed actual publication languages", err)
	}
}

func TestEnvironmentRenderSegmentsCannotPublish(t *testing.T) {
	src, dest, args := buildFixture(t)
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
	t.Setenv("HUGO_RENDERSEGMENTS", "private")
	if err := build(context.Background(), args, io.Discard); err == nil || !strings.Contains(err.Error(), "renderSegments") {
		t.Fatal("native environment-selected partial rendering was accepted", err)
	}
	assertPrevious(t, src, dest)
}

func TestContentSuffixMetadata(t *testing.T) {
	decode := func(raw string) map[string]any {
		var config map[string]any
		if err := json.Unmarshal([]byte(raw), &config); err != nil {
			t.Fatal(err)
		}
		return config
	}
	got := map[string]bool{}
	custom := decode(`{"contenttypes":{"text/x-private-markdown":{}},"mediatypes":{"text/x-private-markdown":{"suffixes":["PRIVMD"]},"text/markdown":{"suffixes":["ignored"]}}}`)
	if err := collectContentSuffixes(custom, got); err != nil || !reflect.DeepEqual(got, map[string]bool{".privmd": true}) {
		t.Fatal("custom content MIME was not resolved from Hugo's content type selection", got, err)
	}
	for _, raw := range []string{
		`{}`,
		`{"contenttypes":{},"mediatypes":{}}`,
		`{"contenttypes":{"text/markdown":{}},"mediatypes":{}}`,
		`{"contenttypes":{"text/markdown":{}},"mediatypes":{"text/markdown":{}}}`,
		`{"contenttypes":{"text/markdown":{}},"mediatypes":{"text/markdown":{"suffixes":"md"}}}`,
		`{"contenttypes":{"text/markdown":{}},"mediatypes":{"text/markdown":{"suffixes":[]}}}`,
		`{"contenttypes":{"text/markdown":{}},"mediatypes":{"text/markdown":{"suffixes":[42]}}}`,
		`{"contenttypes":{"text/markdown":{}},"mediatypes":{"text/markdown":{"suffixes":[""]}}}`,
		`{"contenttypes":{"text/markdown":{}},"mediatypes":{"text/markdown":{"suffixes":["../md"]}}}`,
		`{"contenttypes":{"text/markdown":{}},"mediatypes":{"text/markdown":{"suffixes":[".md"]}}}`,
	} {
		if err := collectContentSuffixes(decode(raw), map[string]bool{}); err == nil {
			t.Error("invalid native suffix metadata accepted", raw)
		}
	}
}

func TestBuildSuccessPublishesCiphertext(t *testing.T) {
	src, dest, args := buildFixture(t)
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
	var log bytes.Buffer
	if err := build(context.Background(), args, &log); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dest, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(testPlaintext)) || bytes.Contains(b, []byte(testPassword)) || strings.Contains(log.String(), testPassword) {
		t.Fatal("publish/log plaintext leak")
	}
	var p envelope
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	plain, err := decryptEnvelope(t, p, testPassword)
	if err != nil || string(plain) != testPlaintext {
		t.Fatal("published content cannot be decrypted", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "previous.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old output was not replaced")
	}
	if dirs, _ := filepath.Glob(filepath.Join(src, ".oink-encrypted-*")); len(dirs) != 0 {
		t.Fatal("private output not cleaned", dirs)
	}
}

func TestInterruptedBuildPreservesPublication(t *testing.T) {
	src, dest, args := buildFixture(t)
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "interrupt")
	ready := filepath.Join(t.TempDir(), "ready")
	t.Setenv("OINK_TEST_READY", ready)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- build(ctx, args, io.Discard) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(ready); err != nil {
		t.Fatal("child never reached staged output", err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("interrupted build published")
	}
	assertPrevious(t, src, dest)
}

func TestDestinationRejectsSourceAndSymlinks(t *testing.T) {
	src, _, args := buildFixture(t)
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
	for _, dest := range []string{src, filepath.Dir(src), filepath.Join(src, "content")} {
		if dest == filepath.Join(src, "content") {
			if err := os.Mkdir(dest, 0755); err != nil {
				t.Fatal(err)
			}
		}
		if err := build(context.Background(), append(args, "--destination", dest), io.Discard); err == nil {
			t.Errorf("unsafe destination accepted: %s", dest)
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("symlink privileges vary on Windows")
	}
	outside := t.TempDir()
	alias := filepath.Join(outside, "alias")
	if err := os.Symlink(src, alias); err != nil {
		t.Fatal(err)
	}
	if err := build(context.Background(), append(args, "--destination", alias), io.Discard); err == nil {
		t.Fatal("destination symlink accepted")
	}
	if err := build(context.Background(), append(args, "--destination", filepath.Join(alias, "content")), io.Discard); err == nil {
		t.Fatal("source directory via symlink ancestor accepted")
	}
}

func TestUnrelatedDestinationIsPreserved(t *testing.T) {
	_, _, args := buildFixture(t)
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
	for _, name := range []string{"unrelated", "public"} {
		for _, marker := range []string{"missing", "invalid", "directory", "symlink"} {
			t.Run(name+"/"+marker, func(t *testing.T) {
				dest := filepath.Join(t.TempDir(), name)
				if err := os.Mkdir(dest, 0755); err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(dest, "keep.txt")
				if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
				mark := filepath.Join(dest, ".oink-encrypted-output")
				switch marker {
				case "invalid":
					if err := os.WriteFile(mark, []byte("unrelated marker"), 0600); err != nil {
						t.Fatal(err)
					}
				case "directory":
					if err := os.Mkdir(mark, 0755); err != nil {
						t.Fatal(err)
					}
				case "symlink":
					if runtime.GOOS == "windows" {
						t.Skip("symlink privileges vary on Windows")
					}
					target := filepath.Join(t.TempDir(), "marker")
					if err := os.WriteFile(target, []byte("oink-encrypt v1\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, mark); err != nil {
						t.Fatal(err)
					}
				}
				if err := build(context.Background(), append(args, "--destination", dest), io.Discard); err == nil {
					t.Error("unrelated destination replaced")
				}
				if got, err := os.ReadFile(file); err != nil || string(got) != "keep" {
					t.Error("unrelated file changed", err)
				}
			})
		}
	}
}

func TestMarkedDestinationCanBeRebuilt(t *testing.T) {
	_, _, args := buildFixture(t)
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
	dest := filepath.Join(t.TempDir(), "release")
	if err := os.Mkdir(dest, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, ".oink-encrypted-output"), []byte("oink-encrypt v1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := build(context.Background(), append(args, "--destination", dest), io.Discard); err != nil {
		t.Fatal("valid helper publication could not be replaced", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "index.html")); err != nil {
		t.Fatal("new output missing", err)
	}
}

func TestDestinationIsRevalidatedBeforePublication(t *testing.T) {
	for _, mutation := range []string{"filled", "marker-replaced", "file", "symlink"} {
		t.Run(mutation, func(t *testing.T) {
			if mutation == "symlink" && runtime.GOOS == "windows" {
				t.Skip("symlink privileges vary on Windows")
			}
			_, _, args := buildFixture(t)
			t.Setenv("OINK_ENCRYPT_TEST_HELPER", "success")
			parent := t.TempDir()
			dest := filepath.Join(parent, "release")
			if err := os.Mkdir(dest, 0755); err != nil {
				t.Fatal(err)
			}
			if mutation == "marker-replaced" {
				if err := os.WriteFile(filepath.Join(dest, ".oink-encrypted-output"), []byte(publicationMarker), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("OINK_TEST_DEST_MUTATION", mutation)
			t.Setenv("OINK_TEST_MUTATION_DEST", dest)
			t.Setenv("OINK_TEST_LINK_TARGET", t.TempDir())
			if err := build(context.Background(), append(args, "--destination", dest), io.Discard); err == nil {
				t.Error("destination changed during the build was replaced")
			}
			if mutation == "symlink" {
				if info, err := os.Lstat(dest); err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Error("replacement symlink was changed", err)
				}
			} else {
				file := dest
				if mutation != "file" {
					file = filepath.Join(dest, "external.txt")
				}
				if b, err := os.ReadFile(file); err != nil || string(b) != "external write during build" {
					t.Error("external writer's data was removed", err)
				}
			}
			if dirs, _ := filepath.Glob(filepath.Join(parent, ".oink-encrypted-*")); len(dirs) != 0 {
				t.Error("private staging was not cleaned", dirs)
			}
		})
	}
}

func TestStagingSymlinkCannotBecomePublication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink privileges vary on Windows")
	}
	src, dest, args := buildFixture(t)
	t.Setenv("OINK_ENCRYPT_TEST_HELPER", "symlink")
	t.Setenv("OINK_TEST_LINK_TARGET", t.TempDir())
	if err := build(context.Background(), args, io.Discard); err == nil {
		t.Fatal("staged symlink published")
	}
	assertPrevious(t, src, dest)
}
