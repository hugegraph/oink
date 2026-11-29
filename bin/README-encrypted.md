# Encrypted articles / 加密文章

## English

Set a non-empty **string** password in Markdown front matter:

```yaml
title: Early preview
description: An explicitly public description.
summary: An explicitly public summary.
password: "demo"
message: "Small-group preview" # Optional password-field placeholder
```

An absent or empty password leaves an article public. `message` alone does not
encrypt it. The default placeholder follows the page's language. Titles, tags,
authors, URLs, dates and explicitly written summaries/descriptions stay public;
body-derived summaries, keywords, reading time and tables of contents do not.

Keep protected Markdown and real passwords in a **private source repository**.
Encryption cannot undo a source-code disclosure or an older public deployment.
The example password above is deliberately weak and is only a demonstration.

### Build and deploy

Ordinary sites still run `hugo`. For an encrypted site, first add this one-time
build guard to the **site configuration** (`hugo.yaml`, not article front matter):

```yaml
params:
  encrypted: true
```

The helper requires the guard. A direct Hugo build then fails even when the only
password declaration lives in a draft, future/expired translation or another
language's content directory. This extra site setting closes a native Hugo
visibility gap without making ordinary sites depend on the helper. Language
configuration must not turn the guard off. Now build with one optional standalone
executable and the same Hugo installation:

```sh
oink-encrypt --source . --destination public -- --minify --environment production
```

Get the binary for your OS/architecture from the **oink-encrypt-binaries**
artifact of the repository's **Encrypted articles** workflow, verify it against
`SHA256SUMS`, rename it to `oink-encrypt` (`oink-encrypt.exe` on Windows), and
put it on your PATH. On Linux/macOS run `chmod +x oink-encrypt` after unpacking.
The workflow builds Linux, macOS and Windows binaries for
amd64 and arm64. Download a build from a commit you trust. End users do not need
Go, Node.js or Python. Maintainers can build the same standard-library-only tool:

```sh
go build -trimpath -o /tmp/oink-encrypt bin/oink-encrypt.go
```

On Windows, use `$env:TEMP\oink-encrypt.exe` as the output path.

The repository's Go version is required to compile from source. Hugo 0.170.1 and
Go 1.27.4 were used for validation. `--hugo /path/to/hugo` selects another binary.
Pass source/destination before `--`; supported ordinary Hugo build flags follow
it. Server/watch mode and arbitrary Hugo subcommands are intentionally excluded.

For a CI secret, name the environment variable instead of storing a password:

```yaml
password_env: OINK_PREVIEW_PASSWORD
message: "Ask the author for the password"
```

```yaml
- name: Build protected site
  env:
    OINK_PREVIEW_PASSWORD: ${{ secrets.OINK_PREVIEW_PASSWORD }}
  run: oink-encrypt -- --minify --environment production
# The deployment step uploads only public/ after the build succeeds.
```

Missing/empty secrets fail the build. Alternatively, `encrypted: true` declares
that protection is required when a private generation step injects `password`;
forgetting the injection then fails instead of treating the article as public.
Do not combine `password` and `password_env`. Unquoted numeric/boolean passwords,
invalid settings and conflicting translation passwords fail closed.

The helper asks Hugo for its content mounts, checks protected pages including
unlisted/headless bundles, and encrypts rendered HTML in memory. It uses a
short-lived, authenticated service bound to loopback; no remote service receives
the password or body. Hugo's remote-resource access is restricted to this exact
local endpoint during the build. Builds that need unrelated `GetRemote` requests
must vendor those public assets first.

Output and caches live in a private `.oink-encrypted-*` staging directory until
all checks succeed. Failures and ordinary interruption preserve the previous
publish directory. A nonempty custom destination must carry a valid helper
output marker; only this site's default `public/` has a migration exception.
Hugo diagnostics can quote source text, so the helper keeps
raw diagnostics in memory and prints only safe errors. A forced process kill can
leave a private staging directory; never deploy it or upload it as a CI artifact.
Only deploy the destination directory after a successful helper exit. A plain
Hugo invocation rejects protected content; it is not the encrypted deployment
command. An incomplete output from any failed build must never be deployed.

### Reading and supported content

Readers enter the password on the article's original URL. Enter submits; an
incorrect password clears the field and starts a 2, 10, 50, 250, 1250… second
wait. Successful unlock resets the count. Reloading locks the page again.
Passwords never enter a browser request, URL, console or persistent storage.
HTTPS (or localhost) and a browser with Web Crypto are required. With JavaScript
disabled, an unsupported browser or damaged ciphertext, the body remains locked.

Markdown, syntax highlighting, mathematical formulas, tables, callouts and Tabs
continue to work after unlocking. Each Duo View pane unlocks independently.
The initial version omits the protected table of contents, including after
unlocking. Print, RSS, Markdown, full-text bundles and search contain only public
metadata/a link, never an alternative plaintext body.

**Body encryption does not encrypt separate files.** Protected page bundles
must contain only their page sources. Authored cover images, embedded media,
attachment links (including extensionless local files), CSS resource references
and dynamic diagram/resource components are rejected. This includes Swagger,
Mermaid, Markmap, PlantUML, maps, ECharts, Infographic, Asciinema and Draw.io;
their DSLs can load files or send content to a remote renderer. Theme CSS, fonts
and scripts remain available. Move genuinely public assets to ordinary public
pages; keep private attachments outside the published site. These checks cover
OINK's built-in templates; custom templates/hooks remain trusted build code and
must honor the same output boundary.

Use canonical page URLs for local links in protected bodies. Existing Hugo alias
redirects still work for readers, but links to them from protected bodies are
conservatively rejected as separate files. Real rendered HTML pages, including
Print outputs, remain valid link targets. Multi-host languages use their own
publication roots when checking attachments.

Translations inherit a shared protection state and password. Missing/empty
values inherit a protected peer; conflicting non-empty values fail the build.
Language-specific passwords are not supported in this version. Write protection
settings explicitly in page front matter: `password`, `password_env` and
`encrypted` in a source cascade are rejected. Configuration-level `cascade`
is not supported by encrypted builds: Hugo serializes its compiled rules as
`{}`, so the helper cannot distinguish a public cascade from a secret one.
Move public cascade settings to section front matter. Hugo removes excluded
translations before templates can inspect their resolved cascade policy; the
helper refuses that ambiguity rather than reproducing Hugo's cascade matcher.
YAML, TOML and JSON front matter are supported; Org-style `#+` front matter is
rejected rather than treated as an unprotected page. Hugo's resolved content
types and suffixes also govern the source-policy scan, including custom suffixes.
In encrypted sites, `include` cannot copy unresolved content files with a
front-matter header. Ordinary sites may include verified public YAML/TOML/JSON
sources, including empty passwords and message-only metadata; explicit
protection or unverifiable headers are still rejected. Keep reusable code/JSON
snippets in assets or page resources when they are not page sources.
Mounting one physical
source file at multiple logical content paths is also rejected; use distinct
source files when different paths are required.
An explicitly supplied `translationKey` must be a string; quote numeric-looking
keys so native and raw-source policy identity cannot differ.
Use Hugo's `disableLanguages` list to disable a language. The helper temporarily
includes those sources in metadata inspection while preserving the original
publication settings. The per-language `disabled: true` form is rejected;
express it with `disableLanguages` instead.
Each encrypted operation gets its own random salt and nonce. `hidden: true` is independent:
combine it with a password to remove discovery entries while retaining the same
URL and the password gate.

### Protocol and security boundary

The only production engine uses Go's `crypto/rand`, PBKDF2-HMAC-SHA256
(600,000 iterations, 256-bit key) and AES-256-GCM. The browser uses Web Crypto.
The version-1 JSON envelope is `{v,iterations,salt,iv,ciphertext}`; salt is 16
random bytes, IV is 12 random bytes, and ciphertext includes the 16-byte GCM tag.
Binary fields use standard padded Base64. Fixed UTF-8 additional authenticated
data is `oink-encrypted:v1`; passwords use UTF-8 without normalization.

The frontend retry delay is a usability deterrent, **not access control**. It can
be bypassed, and anyone can download ciphertext and try passwords offline. The
KDF raises each guess's cost; a short password is still easy to guess. OINK does
not enforce password length/complexity. Hidden controls discoverability only.
Once a reader unlocks an article, they can copy or share its contents.

## 中文

在 Markdown Front Matter 写入非空字符串 `password: "demo"` 即启用加密；
可选 `message` 是密码输入框提示，不单独触发加密。密码未填写或为空时文章公开；
如必须加密但密码由其他步骤注入，请另设 `encrypted: true`，避免漏注入后公开。
标题、标签、作者、URL、日期及手写的 `summary` / `description` 是公开信息；
不会从加密正文生成摘要、搜索正文、目录或阅读时长。

**明文源文件及真实密码必须放在私有仓库。** CI 可用
`password_env: OINK_PREVIEW_PASSWORD` 引用同名环境变量/Secret；缺失或为空会构建失败。
不能同时使用两种密码来源。密码请加引号；不限制长度或复杂度，但短密码易被离线破解。

从 **Encrypted articles** 工作流的 **oink-encrypt-binaries** Artifact 下载对应
系统/架构的独立程序，核对 `SHA256SUMS`，改名并放入 PATH；最终用户无需安装 Go、
Node.js 或 Python。生产构建只需：

```sh
oink-encrypt --source . --destination public -- --minify --environment production
```

普通站点继续直接运行 `hugo`。加密站点须在站点配置中一次性设置
`params.encrypted: true`（与文章 Front Matter 的保护声明不同），工具会核验这个开关；
忘记工具而直接运行 Hugo 时也会失败，即使密码只写在已被排除的草稿/未来/过期翻译里。
各语言不得关闭此全局开关。保护字段须直接写在文章上，不支持在源码或配置 cascade
中设置密码/加密状态。站点配置级 `cascade` 会被 Hugo 序列化为空对象，无法检查，
因此加密构建暂不支持；公开的级联设置可移到 section Front Matter。这样无需主题
重写 Hugo 的级联匹配逻辑。
支持 YAML、TOML、JSON Front Matter；Org 风格的 `#+` 头部会明确报错。
源码策略扫描使用 Hugo 解析后的内容类型和扩展名，也支持自定义后缀。
加密站点的 `include` 不允许复制带 Front Matter 且未解析为页面的内容文件。
普通站点仍可引用已确认公开的 YAML/TOML/JSON 源文件，包括空密码或仅有 message
的元数据；显式要求保护或无法验证的头部仍会被拒绝。非页面用途的代码或 JSON
片段可放在 assets 或页面资源中。
同一物理源文件不能挂载到多个逻辑内容路径，避免译文保护状态因别名丢失。
显式 `translationKey` 须为字符串，数字样式的键请加引号。
停用语言请使用 Hugo 原生 `disableLanguages` 列表；工具仅在元数据检查时纳入这些
源码，实际发布仍保持语言停用。暂不支持语言条目自身的 `disabled: true` 写法。

加密工具仅依赖 Hugo 和操作系统，使用 Go 标准库完成
PBKDF2-HMAC-SHA256（60 万次）与 AES-256-GCM；每次加密独立生成安全随机 Salt/IV。
正文在内存中渲染并交给仅监听本机回环地址、带随机认证令牌的临时服务；不传给远端。
构建期间 Hugo 只允许访问这个精确地址，需要其他远程构建资源时请预先保存到本地。

校验、加密与构建全部成功后才替换发布目录。失败或正常中断保留上次产物，原始诊断
留在内存以防日志引用正文。**CI 仅上传成功构建的 public/**；不得上传源码、缓存或
`.oink-encrypted-*` 私有暂存目录。强制结束进程可能留下暂存目录。直接运行 Hugo
不是加密部署方式，任何失败构建留下的不完整输出都不能发布。
自定义非空目标目录须有有效的工具产物标记；仅当前站点默认的 `public/` 允许首次迁移。

读者在原 URL 输入密码，支持回车、错误提示与重新输入。连续错误分别等待
2 / 10 / 50 / 250 / 1250… 秒，倒计时禁止重试；成功后重置，刷新重新锁定。
密码不进入浏览器网络请求、URL、日志或持久化存储。需要 HTTPS（本机可用 localhost）
及 Web Crypto；禁用 JS、浏览器不支持或密文损坏时不会显示正文。

普通 Markdown、代码高亮/复制、数学公式、表格、提示块和 Tabs 解锁后可用；双语并排
两侧独立输入密码。首版不显示加密文章目录，包括解锁后。RSS、搜索、Markdown、Print、
llms 等输出只保留公开信息/链接。翻译默认共用隐藏状态及密码，缺省值继承，冲突配置
失败，不支持同一文章各语言设置不同密码。Hidden 与 Encrypted 独立，可组合使用。

首版**只加密正文，不加密附件**：加密 Bundle 不得含页面源文件之外的资源；手写封面、
正文媒体、附件链接（含无扩展名本地文件）、CSS 资源与可动态加载资源的组件会被拒绝。
Swagger、Mermaid、Markmap、PlantUML、地图、ECharts、Infographic、Asciinema、Draw.io
暂不支持。主题公共 CSS、字体和脚本正常发布。私人附件请放在发布目录之外；自定义
模板/Hook 属于可信构建代码，也必须遵守正文和资源边界。
加密正文中的站内链接请使用页面的规范 URL；现有 alias 仍可让读者跳转，但正文指向
alias 文件的链接会被保守拒绝。真正渲染的 HTML/Print 页面可正常链接，多主机语言按
各自发布根目录检查附件。

静态站点的前端等待限制可以绕过，攻击者可下载密文离线猜测密码；60 万次派生仅提高
每次猜测的成本，不能让短密码变安全。Hidden 仅减少可发现性，不是访问控制；已获密码
的读者仍可复制、转发正文。加密不能撤回已经公开的源码或旧版部署。
