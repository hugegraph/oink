// oink-encrypt builds an OINK site with Go-standard-library body encryption.
// Build a standalone executable with: go build -trimpath -o oink-encrypt bin/oink-encrypt.go
package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const iterations = 600000
const additionalData = "oink-encrypted:v1"
const maxBody = 16 << 20
const publicationMarker = "oink-encrypt v1\n"

type envelope struct {
	Version    int    `json:"v"`
	Iterations int    `json:"iterations"`
	Salt       string `json:"salt"`
	IV         string `json:"iv"`
	Ciphertext string `json:"ciphertext"`
}

type encryptRequest struct {
	Path        string            `json:"path"`
	BaseURL     string            `json:"baseURL"`
	Password    string            `json:"password"`
	PasswordEnv string            `json:"passwordEnv"`
	Content     string            `json:"content"`
	Validate    bool              `json:"validate"`
	Preflight   bool              `json:"preflight"`
	Required    bool              `json:"required"`
	Paths       bool              `json:"paths"`
	Source      string            `json:"source"`
	Sites       []publicationSite `json:"sites"`
}

func seal(content, password string, entropy io.Reader) (envelope, error) {
	var out envelope
	salt, iv := make([]byte, 16), make([]byte, 12)
	if _, err := io.ReadFull(entropy, salt); err != nil {
		return out, errors.New("secure random salt unavailable")
	}
	if _, err := io.ReadFull(entropy, iv); err != nil {
		return out, errors.New("secure random nonce unavailable")
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, iterations, 32)
	if err != nil {
		return out, errors.New("key derivation failed")
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return out, errors.New("cipher initialization failed")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return out, errors.New("authenticated encryption unavailable")
	}
	sealed := aead.Seal(nil, iv, []byte(content), []byte(additionalData))
	enc := base64.StdEncoding.EncodeToString
	return envelope{1, iterations, enc(salt), enc(iv), enc(sealed)}, nil
}

var environmentName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
var namedAttributeReference = regexp.MustCompile(`&[A-Za-z][A-Za-z0-9]*;?`)

// Scan one start tag, not a DOM. A quote starts a quoted value only after '=';
// the apostrophe in title=it's cannot swallow the next tag. Keep the first
// duplicate attribute, as browsers do, and reject ambiguous malformed names.
func scanHTMLTag(s string) (string, map[string]string, int, error) {
	space := func(c byte) bool { return strings.ContainsRune(" \t\r\n\f", rune(c)) }
	invalid := errors.New("encrypted body contains malformed HTML attributes")
	i := 1 // The caller has found '<' followed by an ASCII letter.
	for i < len(s) && !space(s[i]) && s[i] != '/' && s[i] != '>' {
		if strings.ContainsRune("\"'<\x00=", rune(s[i])) {
			return "", nil, 0, invalid
		}
		i++
	}
	name := strings.ToLower(s[1:i])
	attrs := map[string]string{}
	for i < len(s) {
		for i < len(s) && (space(s[i]) || s[i] == '/') {
			i++
		}
		if i == len(s) {
			break
		}
		if s[i] == '>' {
			return name, attrs, i + 1, nil
		}
		start := i
		for i < len(s) && !space(s[i]) && s[i] != '/' && s[i] != '=' && s[i] != '>' {
			if strings.ContainsRune("\"'<\x00", rune(s[i])) {
				return "", nil, 0, invalid
			}
			i++
		}
		if start == i {
			return "", nil, 0, invalid
		}
		attr := strings.ToLower(s[start:i])
		for i < len(s) && space(s[i]) {
			i++
		}
		value := ""
		if i < len(s) && s[i] == '=' {
			i++
			for i < len(s) && space(s[i]) {
				i++
			}
			if i == len(s) {
				break
			}
			if s[i] == '\'' || s[i] == '"' {
				quote := s[i]
				i++
				start = i
				for i < len(s) && s[i] != quote {
					i++
				}
				if i == len(s) {
					break
				}
				value = s[start:i]
				i++
			} else {
				start = i
				for i < len(s) && !space(s[i]) && s[i] != '>' {
					i++
				}
				value = s[start:i]
			}
		}
		if _, exists := attrs[attr]; !exists {
			// Go's text decoder expands the &not prefix of &notit;, while an
			// HTML attribute preserves it. Reject partial/missing terminators
			// instead of auditing a different URL from the browser's target.
			for _, ref := range namedAttributeReference.FindAllString(value, -1) {
				decoded := html.UnescapeString(ref)
				if decoded != ref && (!strings.HasSuffix(ref, ";") || decoded == html.UnescapeString(strings.TrimSuffix(ref, ";"))+";") {
					return "", nil, 0, errors.New("encrypted body contains ambiguous HTML entities; escape literal ampersands as &amp;")
				}
			}
			attrs[attr] = html.UnescapeString(value)
		}
	}
	return "", nil, 0, invalid
}

// Body-only encryption cannot protect separately requested files. Reject media
// and collect links for the publication audit in the same scan. Theme styles,
// fonts and scripts live outside this rendered-body boundary.
func checkBody(content string) ([]string, error) {
	var links []string
	for offset := 0; offset < len(content); {
		start := strings.IndexByte(content[offset:], '<')
		if start < 0 {
			break
		}
		offset += start + 1
		if offset == len(content) || (content[offset] < 'a' || content[offset] > 'z') && (content[offset] < 'A' || content[offset] > 'Z') {
			continue
		}
		name, attrs, n, err := scanHTMLTag(content[offset-1:])
		if err != nil {
			return nil, err
		}
		offset += n - 1
		switch name {
		case "base", "img", "image", "feimage", "use", "audio", "video", "source", "track", "iframe", "object", "embed", "link", "style":
			return nil, errors.New("encrypted body contains media or external resources; remove them before publishing")
		}
		for _, name := range []string{"src", "srcset", "poster", "background", "xlink:href", "data-src", "data-srcset", "data-poster", "data-td-spec-url"} {
			if _, exists := attrs[name]; exists {
				return nil, errors.New("encrypted body contains media or external resources; remove them before publishing")
			}
		}
		css := strings.ToLower(attrs["style"])
		if strings.Contains(css, `\`) || strings.Contains(css, "/*") || strings.Contains(css, "url") || strings.Contains(css, "image-set") || strings.Contains(css, "@import") {
			return nil, errors.New("encrypted body contains a CSS resource reference")
		}
		if name != "a" && name != "area" {
			continue
		}
		if _, exists := attrs["download"]; exists {
			return nil, errors.New("encrypted body contains an unprotected attachment")
		}
		href := strings.TrimSpace(attrs["href"])
		if strings.Contains(href, `\`) {
			return nil, errors.New("encrypted body contains an ambiguous resource link")
		}
		if _, err := url.Parse(href); err != nil {
			return nil, errors.New("encrypted body contains an invalid resource link")
		}
		if href != "" && !strings.HasPrefix(href, "#") {
			links = append(links, href)
		}
	}
	return links, nil
}

type encryptor struct {
	token     string
	mu        sync.Mutex
	count     int
	failure   string
	checked   bool
	links     []publicationLink
	sites     []publicationTarget
	paths     []string
	files     []sourceFile
	sources   map[string]string
	suffixes  []string
	languages []string
}

type sourceFile struct {
	Empty    bool   `json:"empty"`
	Path     string `json:"path"`
	Filename string `json:"filename"`
}

type publicationLink struct{ href, page, base string }

// Hugo supplies the actual rendered HTML routes, including private-but-linked
// pages. Static HTML is an attachment too; its MIME type does not make it a page.
type publicationSite struct {
	BaseURL    string   `json:"baseURL"`
	PublishDir string   `json:"publishDir"`
	Routes     []string `json:"routes"`
}

type publicationTarget struct {
	base      *url.URL
	directory string
	pages     map[string]bool
}

// A URL without an extension can still be a downloadable file. Inspect local
// link targets after Hugo finishes, including sites hosted under a URL prefix.
func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		if strings.EqualFold(u.Scheme, "http") {
			return "80"
		}
		return ""
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func publicationRelative(base, target *url.URL) (string, bool, error) {
	if !sameOrigin(target, base) {
		return "", false, nil
	}
	if strings.ContainsAny(target.Path, "\\\x00") {
		return "", false, errors.New("attachment target escapes publication directory")
	}
	prefix := strings.TrimSuffix(path.Clean(base.Path+"/"), "/")
	clean := path.Clean("/" + target.Path)
	if clean != prefix && !strings.HasPrefix(clean, prefix+"/") {
		return "", false, nil
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(clean, prefix), "/")
	if rel != "" && !filepath.IsLocal(filepath.FromSlash(rel)) {
		return "", false, errors.New("attachment target escapes publication directory")
	}
	return rel, true, nil
}

func publicationBase(value string) (*url.URL, error) {
	base, err := url.Parse(value)
	if err != nil {
		return nil, errors.New("invalid site URL for resource validation")
	}
	absolute := base.Host != "" && (base.Scheme == "http" || base.Scheme == "https")
	relative := base.Host == "" && base.Scheme == "" && strings.HasPrefix(base.Path, "/")
	if (!absolute && !relative) || base.User != nil || base.RawQuery != "" || base.Fragment != "" || strings.ContainsAny(base.Path, "\\\x00") {
		return nil, errors.New("invalid site URL for resource validation")
	}
	return base, nil
}

func publicationTargets(sites []publicationSite) ([]publicationTarget, error) {
	if len(sites) == 0 {
		return nil, errors.New("Hugo publication routes are missing")
	}
	var targets []publicationTarget
	for _, site := range sites {
		base, err := publicationBase(site.BaseURL)
		if err != nil {
			return nil, err
		}
		dir := filepath.FromSlash(site.PublishDir)
		if dir != "" && (!filepath.IsLocal(dir) || strings.Contains(site.PublishDir, `\`)) {
			return nil, errors.New("invalid Hugo publication directory")
		}
		target := publicationTarget{base, dir, map[string]bool{}}
		for _, route := range site.Routes {
			u, err := url.Parse(route)
			if err != nil || u.Host != "" || u.Scheme != "" || !strings.HasPrefix(u.Path, "/") || u.RawQuery != "" || u.Fragment != "" {
				return nil, errors.New("invalid Hugo publication route")
			}
			rel, local, err := publicationRelative(base, base.ResolveReference(u))
			if err != nil || !local {
				return nil, errors.New("Hugo publication route escapes the site URL")
			}
			if rel == "" || strings.HasSuffix(u.Path, "/") {
				rel = path.Join(rel, "index.html")
			}
			target.pages[filepath.FromSlash(rel)] = true
		}
		// Single-host translations share the publication root and often BaseURL.
		// Merge their routes; a repeated entry must never overwrite another locale.
		merged := false
		for i := range targets {
			previous := &targets[i]
			if sameOrigin(base, previous.base) && path.Clean(base.Path+"/") == path.Clean(previous.base.Path+"/") {
				if dir != previous.directory {
					return nil, errors.New("ambiguous Hugo publication directories")
				}
				for route := range target.pages {
					previous.pages[route] = true
				}
				merged = true
				break
			}
		}
		if !merged {
			targets = append(targets, target)
		}
	}
	return targets, nil
}

func checkPublishedLinks(root string, links []publicationLink, sites []publicationTarget) error {
	for _, link := range links {
		base, err := publicationBase(link.base)
		if err != nil {
			return err
		}
		pageURL, err := base.Parse(link.page)
		if err != nil {
			return errors.New("invalid page URL for resource validation")
		}
		target, err := pageURL.Parse(link.href)
		if err != nil {
			return errors.New("invalid attachment URL")
		}
		var site *publicationTarget
		var rel string
		for i := range sites {
			candidate := &sites[i]
			localPath, local, err := publicationRelative(candidate.base, target)
			if err != nil {
				return err
			}
			if local && (site == nil || len(candidate.base.Path) > len(site.base.Path)) {
				site, rel = candidate, localPath
			}
		}
		if site == nil {
			continue
		}
		// Extensions describe an attachment only within this publication. An
		// external README.md or PHP URL can be an ordinary public web page.
		ext := strings.ToLower(path.Ext(target.Path))
		if ext != "" && ext != ".html" && ext != ".htm" {
			return errors.New("encrypted body contains a file link; attachments are not encrypted")
		}
		filename := filepath.Join(root, site.directory, filepath.FromSlash(rel))
		info, err := os.Stat(filename)
		if err == nil && info.IsDir() {
			rel = path.Join(rel, "index.html")
			filename = filepath.Join(filename, "index.html")
			info, err = os.Stat(filename)
		}
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return errors.New("cannot validate local attachment target")
		}
		if !info.Mode().IsRegular() || !site.pages[filepath.FromSlash(rel)] {
			return errors.New("encrypted body links to an unprotected local attachment")
		}
	}
	return nil
}

func (e *encryptor) reject(w http.ResponseWriter, message string) {
	e.mu.Lock()
	if e.failure == "" {
		e.failure = message
	}
	e.mu.Unlock()
	http.Error(w, message, http.StatusBadRequest)
}

func (e *encryptor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// No CORS, and no GET endpoint: unrelated web pages cannot submit work.
	if r.URL.Path != "/encrypt" || r.Method != http.MethodPost ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Oink-Token")), []byte(e.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("Content-Type") != "application/json" {
		e.reject(w, "encryption request must be JSON")
		return
	}
	var req encryptRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		e.reject(w, "invalid encryption request (maximum body: 16 MiB)")
		return
	}
	if decoder.Decode(new(any)) != io.EOF {
		e.reject(w, "encryption request must contain one JSON object")
		return
	}
	if req.Paths {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"paths": e.paths, "files": e.files, "contentSuffixes": e.suffixes, "configuredLanguages": e.languages})
		return
	}
	if req.Source != "" {
		if _, allowed := e.sources[req.Source]; !allowed {
			e.reject(w, "source metadata is outside the resolved content mounts")
			return
		}
		file, err := os.Open(req.Source)
		if err != nil {
			e.reject(w, "cannot read source metadata")
			return
		}
		// Only Hugo's native front matter decoder consumes this bounded prefix.
		// It is never published or logged; no general filesystem endpoint exists.
		prefix, err := io.ReadAll(io.LimitReader(file, maxBody))
		_ = file.Close()
		if err != nil {
			e.reject(w, "cannot read source metadata")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"source": string(prefix)})
		return
	}
	if req.Preflight {
		if !req.Required {
			e.reject(w, "set params.encrypted: true in every site language before using oink-encrypt")
			return
		}
		sites, err := publicationTargets(req.Sites)
		if err != nil {
			e.reject(w, err.Error())
			return
		}
		e.mu.Lock()
		e.checked = true
		e.sites = sites
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"valid":true}`)
		return
	}
	if req.PasswordEnv != "" {
		if req.Password != "" || !environmentName.MatchString(req.PasswordEnv) {
			e.reject(w, "use exactly one password source")
			return
		}
		req.Password = os.Getenv(req.PasswordEnv)
	}
	if req.Password == "" {
		e.reject(w, "required encryption password is missing or empty")
		return
	}
	if req.Validate {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"valid":true}`)
		return
	}
	links, err := checkBody(req.Content)
	if err != nil {
		e.reject(w, err.Error())
		return
	}
	result, err := seal(req.Content, req.Password, rand.Reader)
	if err != nil {
		e.reject(w, err.Error())
		return
	}
	e.mu.Lock()
	e.count++
	for _, href := range links {
		e.links = append(e.links, publicationLink{href, req.Path, req.BaseURL})
	}
	e.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// Keep diagnostics in bounded memory. Hugo/render hooks can quote source text;
// raw diagnostics must never be copied into public CI logs or artifact files.
type privateLog struct {
	data      []byte
	truncated bool
}

func (b *privateLog) Write(p []byte) (int, error) {
	n := len(p)
	if len(b.data)+n > maxBody {
		b.truncated = true
	}
	if len(b.data) < maxBody {
		b.data = append(b.data, p[:min(len(p), maxBody-len(b.data))]...)
	}
	return n, nil
}

func safeFailure(log []byte) string {
	for _, message := range []string{
		"missing password or conflicting translation configuration",
		"remove page resources; body encryption does not protect attachments",
		"remove authored media; body encryption does not protect attachments",
		"dynamic diagrams and resource components are not supported",
		"protected or unpublished page sources cannot be included",
		"build with oink-encrypt; ordinary Hugo must not publish protected content",
		"encryption failed; no plaintext fallback",
	} {
		if bytes.Contains(log, []byte(message)) {
			return message
		}
	}
	return "Hugo failed; source-bearing diagnostics were withheld from the public build log"
}

func validHugoArgs(args []string) error {
	// Accept ordinary build switches only. Never let a positional Hugo
	// subcommand mutate sources, or let a flag bypass the private output.
	values := map[string]bool{"--baseURL": true, "-b": true, "--config": true, "--configDir": true, "--environment": true, "-e": true, "--themesDir": true, "-t": true, "--theme": true, "--clock": true}
	booleans := map[string]bool{"--minify": true, "--gc": true, "--cleanDestinationDir": true, "--printPathWarnings": true, "--buildDrafts": true, "-D": true, "--buildExpired": true, "-E": true, "--buildFuture": true, "-F": true, "--ignoreCache": true, "--quiet": true}
	for i := 0; i < len(args); i++ {
		name, _, assigned := strings.Cut(args[i], "=")
		if values[name] {
			if !assigned {
				i++
				if i >= len(args) || strings.HasPrefix(args[i], "-") {
					return errors.New("missing Hugo build flag value")
				}
			}
		} else if !booleans[name] {
			return errors.New("unsupported Hugo argument; pass source/destination before -- and only ordinary build flags after it")
		}
	}
	return nil
}

func containsProtection(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			switch strings.ToLower(key) {
			case "password", "password_env", "encrypted":
				return true
			}
			if containsProtection(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if containsProtection(child) {
				return true
			}
		}
	}
	return false
}

func hasSecurityCascade(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			if strings.EqualFold(key, "cascade") && containsProtection(child) {
				return true
			}
			if hasSecurityCascade(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if hasSecurityCascade(child) {
				return true
			}
		}
	}
	return false
}

// Decode Hugo's own resolved configuration rather than duplicating its YAML,
// TOML, merge, environment or cascade implementation. An excluded translation
// has no resolved Page, so protection cascades cannot safely be inherited from
// it. Version one requires explicit page settings instead of guessing rules.
func collectContentSuffixes(config map[string]any, suffixes map[string]bool) error {
	content, ok := config["contenttypes"].(map[string]any)
	media, mediaOK := config["mediatypes"].(map[string]any)
	if !ok || !mediaOK || len(content) == 0 {
		return errors.New("cannot inspect Hugo content media types")
	}
	for name := range content {
		kind, ok := media[name].(map[string]any)
		if !ok {
			return errors.New("cannot resolve Hugo content media type")
		}
		values, ok := kind["suffixes"].([]any)
		if !ok || len(values) == 0 {
			return errors.New("cannot inspect Hugo content suffixes")
		}
		for _, value := range values {
			suffix, ok := value.(string)
			if !ok || suffix == "" || strings.ContainsAny(suffix, ".\\/\x00") || strings.TrimSpace(suffix) != suffix {
				return errors.New("invalid Hugo content suffix metadata")
			}
			if suffixes != nil {
				suffixes["."+strings.ToLower(suffix)] = true
			}
		}
	}
	return nil
}

func checkConfiguration(ctx context.Context, hugo string, mountCommand []string, suffixes, configuredLanguages map[string]bool) error {
	// Without printZero, Hugo omits language entries whose settings are all
	// defaults. The full resolved metadata is needed to recognize their suffixes.
	command := append([]string{"config", "--format", "json", "--printZero"}, mountCommand[2:]...)
	read := func(args []string, includeDisabled bool) (map[string]any, error) {
		cmd := exec.CommandContext(ctx, hugo, args...)
		if includeDisabled {
			// Inspect disabled translations without enabling their publication.
			cmd.Env = append(os.Environ(), "HUGO_DISABLELANGUAGES=")
		}
		output, diagnostics := &privateLog{}, &privateLog{}
		cmd.Stdout, cmd.Stderr = output, diagnostics
		if err := cmd.Run(); err != nil {
			return nil, errors.New("cannot resolve Hugo encryption configuration")
		}
		var config map[string]any
		if output.truncated || json.Unmarshal(output.data, &config) != nil {
			return nil, errors.New("cannot inspect Hugo encryption configuration")
		}
		return config, nil
	}
	original, err := read(command, false)
	if err != nil {
		return err
	}
	disabledLanguages := []any{}
	if value := original["disablelanguages"]; value != nil {
		var ok bool
		disabledLanguages, ok = value.([]any)
		if !ok {
			return errors.New("cannot inspect Hugo disabled language metadata")
		}
	}
	// A disabled suffix may be valid without a languages.<name> declaration.
	// Preserve it from the actual build configuration, but never pass an
	// undeclared name to Hugo's --lang selector.
	for _, value := range disabledLanguages {
		language, ok := value.(string)
		if !ok || language == "" {
			return errors.New("cannot inspect Hugo disabled language metadata")
		}
		if configuredLanguages != nil {
			configuredLanguages[strings.ToLower(language)] = true
		}
	}
	languages := []string{""}
	for i := 0; i < len(languages); i++ {
		args := append([]string(nil), command...)
		if languages[i] != "" {
			args = append(args, "--lang", languages[i])
		}
		config := original
		if i > 0 || len(disabledLanguages) > 0 {
			config, err = read(args, true)
			if err != nil {
				return err
			}
		}
		params, _ := config["params"].(map[string]any)
		if params["encrypted"] != true {
			return errors.New("set params.encrypted: true before using oink-encrypt")
		}
		if value := config["rendersegments"]; value != nil {
			segments, ok := value.([]any)
			if !ok || len(segments) != 0 {
				return errors.New("encrypted builds do not support renderSegments; render the complete site")
			}
		}
		// Hugo serializes its compiled top-level cascade as {}, hiding the
		// underlying keys. A non-null value is not safely distinguishable
		// from a password cascade. Source-front-matter cascades are inspected
		// by Hugo templates and may still use ordinary presentation settings.
		// printZero emits null for the ordinary unconfigured pointer.
		if config["cascade"] != nil {
			return errors.New("configuration-level cascade is unsupported by encrypted builds; move public cascades to section front matter")
		}
		if hasSecurityCascade(config) {
			return errors.New("encryption settings cannot use cascade; set them explicitly on page sources")
		}
		// Hugo already resolved media type overrides and content type selection.
		// Use that result, including custom/language-specific suffixes, rather
		// than maintaining a second list of what Hugo recognizes as a page.
		if err := collectContentSuffixes(config, suffixes); err != nil {
			return err
		}
		if i == 0 {
			defaultLanguage, ok := config["defaultcontentlanguage"].(string)
			all, allOK := config["languages"].(map[string]any)
			if !ok || defaultLanguage == "" || !allOK || len(all) == 0 {
				return errors.New("cannot inspect Hugo language metadata")
			}
			if configuredLanguages != nil {
				configuredLanguages[strings.ToLower(defaultLanguage)] = true
			}
			for lang, value := range all {
				settings, ok := value.(map[string]any)
				disabled, typed := settings["disabled"].(bool)
				if !ok || !typed || lang == "" {
					return errors.New("cannot inspect Hugo language metadata")
				}
				if disabled {
					return errors.New("encrypted builds require disableLanguages instead of languages.<lang>.disabled")
				}
				if configuredLanguages != nil {
					configuredLanguages[strings.ToLower(lang)] = true
				}
				if lang != defaultLanguage {
					languages = append(languages, lang)
				}
			}
			sort.Strings(languages[1:])
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}

// Ask Hugo for its resolved mounts, then enumerate names only. Hugo's GetPage
// owns front matter, language selection and module overlays. Its ordinary page
// collections omit list:never pages, which may still publish bundle resources.
func contentPaths(ctx context.Context, hugo, src, private, dest string, args []string, files map[string]string, suffixes, languages map[string]bool) ([]string, error) {
	command := []string{"config", "mounts", "--source", src, "--cacheDir", filepath.Join(private, "cache")}
	values := map[string]bool{"--baseURL": true, "-b": true, "--config": true, "--configDir": true, "--environment": true, "-e": true, "--themesDir": true, "--theme": true, "-t": true, "--clock": true}
	for i := 0; i < len(args); i++ {
		name, _, assigned := strings.Cut(args[i], "=")
		if values[name] {
			command = append(command, args[i])
			if !assigned {
				i++
				command = append(command, args[i])
			}
		}
	}
	if err := checkConfiguration(ctx, hugo, command, suffixes, languages); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, hugo, command...)
	cmd.Env = append(os.Environ(), "HUGO_DISABLELANGUAGES=")
	output, diagnostics := &privateLog{}, &privateLog{}
	cmd.Stdout, cmd.Stderr = output, diagnostics
	if err := cmd.Run(); err != nil {
		return nil, errors.New("cannot resolve Hugo content mounts")
	}
	if output.truncated {
		return nil, errors.New("Hugo mount metadata exceeds safe inspection limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(output.data))
	names := map[string]bool{}
	physicalNames := map[string]string{}
	var contentRoots, staticRoots []string
	for {
		var module struct {
			Dir    string                            `json:"dir"`
			Mounts []struct{ Source, Target string } `json:"mounts"`
		}
		if err := decoder.Decode(&module); err == io.EOF {
			break
		} else if err != nil {
			return nil, errors.New("invalid Hugo content mount metadata")
		}
		for _, mount := range module.Mounts {
			root := mount.Source
			if !filepath.IsAbs(root) {
				root = filepath.Join(module.Dir, root)
			}
			root = filepath.Clean(root)
			original := root
			if resolved, err := filepath.EvalSymlinks(root); err == nil {
				root = resolved
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, errors.New("cannot resolve Hugo source mount")
			}
			if pathsOverlap(root, dest) {
				return nil, errors.New("destination overlaps a Hugo source mount")
			}
			content := mount.Target == "content" || strings.HasPrefix(mount.Target, "content/")
			static := mount.Target == "static" || strings.HasPrefix(mount.Target, "static/")
			if content || static {
				other := contentRoots
				if content {
					other = staticRoots
				}
				for _, previous := range other {
					if pathsOverlap(root, previous) {
						return nil, errors.New("content and static mounts overlap; use separate source directories")
					}
				}
				if content {
					contentRoots = append(contentRoots, root)
				} else {
					staticRoots = append(staticRoots, root)
				}
			}
			if !content {
				continue
			}
			if original != root {
				return nil, errors.New("encrypted builds do not accept content symlinks")
			}
			if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err := filepath.WalkDir(root, func(filename string, entry os.DirEntry, err error) error {
				if err != nil {
					return errors.New("cannot inspect content mount")
				}
				if entry.Type()&os.ModeSymlink != 0 {
					return errors.New("encrypted builds do not accept content symlinks")
				}
				if entry.IsDir() {
					return nil
				}
				rel, err := filepath.Rel(root, filename)
				if err != nil {
					return errors.New("invalid mounted content path")
				}
				if rel == "." {
					rel = ""
				}
				name := "/" + strings.TrimPrefix(path.Join(mount.Target, filepath.ToSlash(rel)), "content/")
				if previous, exists := physicalNames[filename]; exists && previous != name {
					return errors.New("a source file is mounted at multiple content paths; use one logical path per physical source")
				}
				physicalNames[filename] = name
				names[name] = true
				if files != nil {
					files[filename] = name
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
	}
	paths := make([]string, 0, len(names))
	for name := range names {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	return paths, nil
}

func checkDestination(dest string) error {
	info, err := os.Lstat(dest)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("cannot inspect destination")
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("destination must be a directory, not a file or symlink")
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		return errors.New("cannot inspect destination contents")
	}
	if len(entries) > 0 {
		marker := filepath.Join(dest, ".oink-encrypted-output")
		info, err := os.Lstat(marker)
		if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(publicationMarker)) {
			return errors.New("destination is non-empty and unmarked; move existing output aside or choose a new empty destination before the first encrypted build")
		}
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != publicationMarker {
			return errors.New("destination has an invalid oink-encrypt publication marker")
		}
	}
	return nil
}

func build(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("oink-encrypt", flag.ContinueOnError)
	flags.SetOutput(stdout)
	source := flags.String("source", ".", "Hugo site directory")
	destination := flags.String("destination", "public", "publish directory, relative to source")
	hugo := flags.String("hugo", "hugo", "Hugo executable")
	flags.Usage = func() {
		fmt.Fprintln(stdout, "Usage: oink-encrypt [--source DIR] [--destination DIR] [--hugo PATH] -- [Hugo build flags]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if err := validHugoArgs(flags.Args()); err != nil {
		return err
	}
	src, err := filepath.Abs(*source)
	if err != nil {
		return errors.New("invalid source directory")
	}
	src, err = filepath.EvalSymlinks(src)
	if err != nil {
		return errors.New("source directory does not exist")
	}
	dest := *destination
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(src, dest)
	}
	dest = filepath.Clean(dest)
	if rel, err := filepath.Rel(dest, src); err != nil || rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
		return errors.New("destination must not contain the source directory")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return errors.New("cannot create destination parent")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return errors.New("cannot resolve destination parent")
	}
	dest = filepath.Join(parent, filepath.Base(dest))
	if rel, err := filepath.Rel(dest, src); err != nil || rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
		return errors.New("destination must not contain the source directory")
	}
	if rel, err := filepath.Rel(src, dest); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		first := strings.Split(rel, string(os.PathSeparator))[0]
		for _, input := range []string{"content", "layouts", "assets", "static", "data", "i18n", "archetypes", "config", "themes", ".git"} {
			if first == input {
				return errors.New("destination overlaps a Hugo source directory")
			}
		}
	}
	if err := checkDestination(dest); err != nil {
		return err
	}
	private, err := os.MkdirTemp(filepath.Dir(dest), ".oink-encrypted-")
	if err != nil {
		return errors.New("cannot create private build directory")
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(private)
		}
	}()
	staging := filepath.Join(private, "public")
	files := map[string]string{}
	suffixes := map[string]bool{}
	languages := map[string]bool{}
	paths, err := contentPaths(ctx, *hugo, src, private, dest, flags.Args(), files, suffixes, languages)
	if err != nil {
		return err
	}
	tokenBytes := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, tokenBytes); err != nil {
		return errors.New("secure random token unavailable")
	}
	e := &encryptor{token: base64.RawURLEncoding.EncodeToString(tokenBytes), paths: paths, sources: files}
	for suffix := range suffixes {
		e.suffixes = append(e.suffixes, suffix)
	}
	sort.Strings(e.suffixes)
	for language := range languages {
		e.languages = append(e.languages, language)
	}
	sort.Strings(e.languages)
	for filename, name := range files {
		info, err := os.Stat(filename)
		if err != nil {
			return errors.New("cannot inspect source metadata")
		}
		e.files = append(e.files, sourceFile{info.Size() == 0, name, filename})
	}
	sort.Slice(e.files, func(i, j int) bool { return e.files[i].Filename < e.files[j].Filename })
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errors.New("cannot start local encryption service")
	}
	server := &http.Server{Handler: e, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()
	command := append([]string{"--source", src, "--destination", staging, "--cacheDir", filepath.Join(private, "cache"), "--noBuildLock"}, flags.Args()...)
	cmd := exec.CommandContext(ctx, *hugo, command...)
	endpoint := "http://" + listener.Addr().String() + "/encrypt"
	cmd.Env = append(os.Environ(),
		"HUGO_OINK_ENCRYPT_URL="+endpoint,
		"HUGO_SECURITY_HTTP_URLS=^"+regexp.QuoteMeta(endpoint)+"$",
		"HUGO_OINK_ENCRYPT_TOKEN="+e.token,
		"HUGO_RESOURCEDIR="+filepath.Join(private, "resources"),
		"HUGO_CACHEDIR="+filepath.Join(private, "cache"),
		"HUGO_PANICONWARNING=false")
	log := &privateLog{}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		e.mu.Lock()
		failure := e.failure
		e.mu.Unlock()
		if failure != "" {
			return errors.New(failure)
		}
		if ctx.Err() != nil {
			return errors.New("build interrupted; previous published output preserved")
		}
		return errors.New(safeFailure(log.data))
	}
	e.mu.Lock()
	count, failure, checked := e.count, e.failure, e.checked
	links := append([]publicationLink(nil), e.links...)
	sites := append([]publicationTarget(nil), e.sites...)
	e.mu.Unlock()
	if failure != "" {
		return errors.New(failure)
	}
	if !checked {
		return errors.New("OINK encryption preflight did not run; no output published")
	}
	if err := ctx.Err(); err != nil {
		return errors.New("build interrupted before publication")
	}
	if info, err := os.Lstat(staging); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("Hugo produced no publish directory")
	}
	if err := filepath.WalkDir(staging, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return errors.New("cannot inspect publication files")
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("publication must not contain symlinks")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := checkPublishedLinks(staging, links, sites); err != nil {
		return err
	}
	// The previous output stays untouched through the entire build. Both
	// directories are on the same filesystem; restore it if replacement fails.
	if err := os.WriteFile(filepath.Join(staging, ".oink-encrypted-output"), []byte(publicationMarker), 0644); err != nil {
		return errors.New("cannot mark completed output")
	}
	previous := filepath.Join(private, "previous")
	if ctx.Err() != nil {
		return errors.New("build interrupted before publication")
	}
	// A different local writer may have changed an initially empty destination
	// during rendering. Reapply the same ownership/type rules before replacing it.
	if err := checkDestination(dest); err != nil {
		return err
	}
	hadPrevious := false
	if _, err := os.Lstat(dest); err == nil {
		if err := os.Rename(dest, previous); err != nil {
			return errors.New("cannot preserve previous publish directory")
		}
		hadPrevious = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot inspect destination before publication")
	}
	if err := os.Rename(staging, dest); err != nil {
		if hadPrevious {
			if err := os.Rename(previous, dest); err != nil {
				cleanup = false
				return fmt.Errorf("publication and rollback failed; recover the previous output from %s", previous)
			}
		}
		return errors.New("publication failed; previous output restored")
	}
	fmt.Fprintf(stdout, "Built site with %d encrypted page(s). Published: %s\n", count, dest)
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := build(ctx, os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "oink-encrypt:", err)
		os.Exit(1)
	}
}
