'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { webcrypto } = require('node:crypto');
const encrypted = require('../../assets/js/encrypted.js');

const utf8 = new TextEncoder();
const base64 = (bytes) => Buffer.from(bytes).toString('base64');

async function encrypt(html, password, iterations = 100000) {
  const salt = webcrypto.getRandomValues(new Uint8Array(16));
  const iv = webcrypto.getRandomValues(new Uint8Array(12));
  const material = await webcrypto.subtle.importKey('raw', utf8.encode(password), 'PBKDF2', false, ['deriveKey']);
  const key = await webcrypto.subtle.deriveKey(
    { name: 'PBKDF2', hash: 'SHA-256', salt, iterations }, material,
    { name: 'AES-GCM', length: 256 }, false, ['encrypt'],
  );
  const ciphertext = await webcrypto.subtle.encrypt(
    { name: 'AES-GCM', iv, additionalData: utf8.encode(encrypted.AAD), tagLength: 128 }, key, utf8.encode(html),
  );
  return { v: 1, iterations, salt: base64(salt), iv: base64(iv), ciphertext: base64(ciphertext) };
}

test('decrypts the independently generated Go standard-library protocol vector', async () => {
  // Go crypto/pbkdf2 + crypto/aes + crypto/cipher.NewGCM; deterministic salt
  // and IV are fixture values only. Production uses crypto/rand for both.
  const payload = {
    v: 1, iterations: 600000, salt: 'AAECAwQFBgcICQoLDA0ODw==',
    iv: 'AAECAwQFBgcICQoL', ciphertext: 'rnCmKO2G/CXsxWR/PHJD5qodVsSYjThZYnAFaiZ8dKL/yw==',
  };
  assert.equal(await encrypted.decrypt(payload, 'demo', webcrypto), '<p>秘密 🔐</p>');
});

test('Web Crypto decrypts Unicode HTML and an unmodified weak password at production cost', async () => {
  const html = '<h2>私密 👩🏽‍💻</h2><p>naïve e\u0301 &lt;code&gt;</p>\n';
  const payload = await encrypt(html, 'a', 600000);
  assert.equal(await encrypted.decrypt(payload, 'a', webcrypto), html);
});

test('password encoding preserves spaces, Unicode and embedded NUL bytes', async () => {
  const password = ' 密码\u0000e\u0301 ';
  const payload = await encrypt('<p>Protected body</p>', password);
  assert.equal(await encrypted.decrypt(payload, password, webcrypto), '<p>Protected body</p>');
  await assert.rejects(encrypted.decrypt(payload, password.trim(), webcrypto));
});

test('wrong passwords and changes to salt, nonce, ciphertext or tag do not yield plaintext', async () => {
  const payload = await encrypt('<p>never leaked</p>', 'demo');
  await assert.rejects(encrypted.decrypt(payload, 'wrong', webcrypto));
  for (const field of ['salt', 'iv', 'ciphertext']) {
    const changed = Buffer.from(payload[field], 'base64');
    changed[0] ^= 1;
    await assert.rejects(encrypted.decrypt({ ...payload, [field]: base64(changed) }, 'demo', webcrypto));
  }
  const tag = Buffer.from(payload.ciphertext, 'base64');
  tag[tag.length - 1] ^= 1;
  await assert.rejects(encrypted.decrypt({ ...payload, ciphertext: base64(tag) }, 'demo', webcrypto));
});

test('unsupported versions, excessive KDF work and malformed encodings fail before deriving a key', async () => {
  const payload = await encrypt('body', 'demo');
  const cases = [
    null, {}, { ...payload, v: 2 }, { ...payload, iterations: 0 },
    { ...payload, iterations: 2000001 }, { ...payload, iterations: 600000.5 },
    { ...payload, salt: base64(new Uint8Array(15)) },
    { ...payload, iv: base64(new Uint8Array(13)) },
    { ...payload, ciphertext: base64(new Uint8Array(15)) },
    { ...payload, salt: payload.salt.slice(0, -2) + '**' },
    { ...payload, salt: payload.salt + '\n' },
  ];
  for (const item of cases) assert.throws(() => encrypted.decodePayload(item));
});

test('backoff is 2, 10, 50, 250, 1250 seconds and safely saturates', () => {
  assert.deepEqual([1, 2, 3, 4, 5].map(encrypted.waitSeconds), [2, 10, 50, 250, 1250]);
  assert.equal(encrypted.waitSeconds(0), 0);
  assert.equal(encrypted.waitSeconds(Number.MAX_SAFE_INTEGER), encrypted.MAX_WAIT_SECONDS);
  assert.ok(Number.isFinite(encrypted.waitSeconds(14) * 1000));
});

function node() {
  const attributes = new Map();
  const listeners = new Map();
  return {
    disabled: true, hidden: true, value: '', textContent: '', innerHTML: '', focused: false, removed: false,
    classList: { add() {} },
    hasAttribute: (name) => attributes.has(name),
    getAttribute: (name) => attributes.get(name) ?? null,
    setAttribute: (name, value) => attributes.set(name, String(value)),
    removeAttribute: (name) => attributes.delete(name),
    addEventListener: (name, listener) => listeners.set(name, listener),
    dispatchEvent(event) { this.lastEvent = event; },
    focus() { this.focused = true; },
    remove() { this.removed = true; },
  };
}

function environment(payload, { crypto = webcrypto, secure = true } = {}) {
  const form = node();
  const input = node();
  const button = node();
  const status = node();
  const countdown = node();
  const feedback = node();
  const body = node();
  const source = node();
  source.textContent = JSON.stringify(payload);
  const labels = node();
  labels.textContent = JSON.stringify({ working: 'Unlocking', error: 'Incorrect or damaged.',
    wait: 'Wait {seconds}s.', unavailable: 'Unavailable', opened: 'Unlocked' });
  const root = node();
  const elements = new Map([
    ['form', form], ['[data-td-encrypted-password]', input], ['[data-td-encrypted-submit]', button],
    ['[data-td-encrypted-status]', status], ['[data-td-encrypted-body]', body],
    ['[data-td-encrypted-countdown]', countdown], ['[data-td-encrypted-feedback]', feedback],
    ['[data-td-encrypted-payload]', source], ['[data-td-encrypted-labels]', labels],
  ]);
  root.querySelector = (selector) => elements.get(selector);
  let time = 0;
  let timerID = 0;
  const timers = new Map();
  const doc = { baseURI: 'https://example.test/post/', querySelectorAll: () => [] };
  const win = {
    crypto, isSecureContext: secure, performance: { now: () => time },
    setTimeout(fn, delay) {
      assert.ok(delay > 0 && delay <= 1000, 'long waits must use short timer ticks');
      timers.set(++timerID, { fn, at: time + delay });
      return timerID;
    },
    clearTimeout: (id) => timers.delete(id),
    CustomEvent: class { constructor(type, options) { this.type = type; Object.assign(this, options); } },
  };
  const submit = async () => {
    let prevented = false;
    await controller.submit({ preventDefault() { prevented = true; } });
    assert.equal(prevented, true);
  };
  function advance(ms) {
    time += ms;
    for (const [id, timer] of Array.from(timers)) {
      if (timer.at <= time) { timers.delete(id); timer.fn(); }
    }
  }
  const controller = encrypted.enhance(root, doc, win);
  return { root, form, input, button, status, countdown, body, source, controller, submit, advance, timers, doc, win };
}

test('keyboard submit locks immediately, clears the input and initializes only after successful authentication', async () => {
  const payload = await encrypt('<h2>Secret heading</h2>', 'demo');
  const env = environment(payload);
  env.input.value = 'demo';
  const first = env.submit();
  assert.equal(env.input.value, '');
  assert.equal(env.button.disabled, true);
  assert.equal(env.body.innerHTML, '');
  await env.submit(); // A concurrent click/Enter must not start another KDF.
  await first;
  assert.equal(env.body.innerHTML, '<h2>Secret heading</h2>');
  assert.equal(env.body.hidden, false);
  assert.equal(env.body.focused, true);
  assert.equal(env.form.removed, true);
  assert.equal(env.source.removed, true);
  assert.equal(env.status.textContent, 'Unlocked');
  assert.equal(env.root.lastEvent.type, 'td:content-unlocked');
  assert.equal(env.timers.size, 0);
  assert.equal(encrypted.enhance(env.root, env.doc, env.win), null);
});

test('five consecutive failures block resubmission, update remaining time and accept a correct retry', async () => {
  const payload = await encrypt('<p>Recovered</p>', 'demo');
  const env = environment(payload);
  for (const seconds of [2, 10, 50, 250, 1250]) {
    env.input.value = 'wrong';
    await env.submit();
    assert.equal(env.body.innerHTML, '');
    assert.equal(env.button.disabled, true);
    assert.equal(env.status.textContent, 'Incorrect or damaged.');
    assert.match(env.countdown.textContent, new RegExp(`Wait ${seconds}s\\.`));
    env.input.value = 'demo';
    await env.submit();
    assert.equal(env.body.innerHTML, '', 'correct password must also wait');
    env.advance(1000);
    assert.match(env.countdown.textContent, new RegExp(`Wait ${seconds - 1}s\\.`));
    env.advance((seconds - 1) * 1000);
    assert.equal(env.button.disabled, false);
  }
  env.input.value = 'demo';
  await env.submit();
  assert.equal(env.body.innerHTML, '<p>Recovered</p>');
  assert.equal(env.timers.size, 0);
});

test('countdown ticks do not repeatedly rewrite the live error announcement', async () => {
  const env = environment(await encrypt('private', 'demo'));
  env.input.value = 'wrong';
  await env.submit();
  const announcement = env.status.textContent;
  let updates = 0;
  Object.defineProperty(env.status, 'textContent', {
    get: () => announcement, set() { updates += 1; },
  });
  env.advance(1000);
  assert.match(env.countdown.textContent, /Wait 1s/);
  env.advance(1000);
  assert.equal(env.countdown.textContent, '');
  assert.equal(env.button.disabled, false);
  assert.equal(updates, 0);
});

test('a new document is locked again and forms do not share passwords or retry state', async () => {
  const payload = await encrypt('private', 'demo');
  const first = environment(payload);
  first.input.value = 'demo';
  await first.submit();
  const second = environment(payload);
  assert.equal(second.body.innerHTML, '');
  assert.equal(second.body.hidden, true);
  assert.equal(second.input.value, '');
  assert.equal(second.button.disabled, false);
});

test('unavailable Web Crypto, insecure contexts and corrupt envelopes remain locked', async () => {
  const payload = await encrypt('private', 'demo');
  for (const options of [{ crypto: {} }, { secure: false }]) {
    const env = environment(payload, options);
    assert.equal(env.controller, null);
    assert.equal(env.status.textContent, 'Unavailable');
    assert.equal(env.input.disabled, true);
    assert.equal(env.button.disabled, true);
    assert.equal(env.body.innerHTML, '');
  }
  const env = environment({ ...payload, v: 42 });
  assert.equal(env.controller, null);
  assert.equal(env.body.innerHTML, '');
  assert.equal(env.input.disabled, true);
});

test('password inputs have no serializable name and start disabled when JavaScript is unavailable', () => {
  const template = fs.readFileSync(path.join(__dirname, '../../layouts/_partials/encrypted/form.html'), 'utf8');
  const input = template.match(/<input[^>]+type="password"[^>]*>/s)[0];
  assert.match(input, /\bdisabled\b/);
  assert.doesNotMatch(input, /\bname\s*=/);
  assert.match(template, /<button[^>]*\bdisabled\b/);
  assert.match(template, /<noscript>/);
});

test('deferred enhancements load once in order, keep SRI and reject off-origin script URLs', async () => {
  const script = (url, module = false) => {
    const item = node();
    item.setAttribute('data-td-encrypted-script', url);
    item.setAttribute('integrity', 'sha384-test');
    item.setAttribute('crossorigin', 'anonymous');
    if (module) item.setAttribute('data-td-encrypted-type', 'module');
    return item;
  };
  const sources = [script('/js/tabs.js'), script('https://foreign.test/secret.js'),
    script('/js/missing.js'), script('/js/components.js', true)];
  const loaded = [];
  const doc = {
    baseURI: 'https://example.test/post/',
    querySelectorAll: () => sources,
    createElement: () => node(),
    head: {
      appendChild(item) {
        loaded.push(item);
        queueMicrotask(() => item.src.endsWith('/missing.js') ? item.onerror() : item.onload());
      },
    },
  };
  await encrypted.loadDeferredScripts(doc);
  await encrypted.loadDeferredScripts(doc);
  assert.deepEqual(loaded.map((item) => item.src), [
    'https://example.test/js/tabs.js', 'https://example.test/js/missing.js',
    'https://example.test/js/components.js',
  ]);
  assert.ok(loaded.every((item) => item.getAttribute('integrity') === 'sha384-test'));
  assert.ok(loaded.every((item) => item.getAttribute('crossorigin') === 'anonymous'));
  assert.ok(loaded.every((item) => item.async === false));
  assert.equal(loaded[2].type, 'module');
});
