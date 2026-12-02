// Body encryption is performed at build time. This adapter only decrypts in
// memory; the password never leaves the form through a request or storage.
(function (global) {
  'use strict';

  const AAD = 'oink-encrypted:v1';
  const MAX_WAIT_SECONDS = 2147483647;
  const deferred = new WeakMap();

  function fromBase64(value, length) {
    if (typeof value !== 'string' || !value.length || value.length % 4) {
      throw new Error('Invalid encrypted data');
    }
    const binary = global.atob(value);
    if (global.btoa(binary) !== value) throw new Error('Invalid encrypted data');
    const bytes = Uint8Array.from(binary, (char) => char.charCodeAt(0));
    if (length && bytes.length !== length) throw new Error('Invalid encrypted data');
    return bytes;
  }

  function decodePayload(payload) {
    if (!payload || payload.v !== 1 || !Number.isSafeInteger(payload.iterations) ||
        payload.iterations < 100000 || payload.iterations > 2000000) {
      throw new Error('Unsupported encrypted data');
    }
    const result = {
      iterations: payload.iterations,
      salt: fromBase64(payload.salt, 16),
      iv: fromBase64(payload.iv, 12),
      ciphertext: fromBase64(payload.ciphertext),
    };
    if (result.ciphertext.length < 16) throw new Error('Invalid encrypted data');
    return result;
  }

  async function decrypt(payload, password, crypto = global.crypto) {
    const data = decodePayload(payload);
    const encoder = new TextEncoder();
    const bytes = encoder.encode(password);
    password = '';
    let plain;
    try {
      const material = await crypto.subtle.importKey('raw', bytes, 'PBKDF2', false, ['deriveKey']);
      const key = await crypto.subtle.deriveKey(
        { name: 'PBKDF2', hash: 'SHA-256', salt: data.salt, iterations: data.iterations },
        material, { name: 'AES-GCM', length: 256 }, false, ['decrypt'],
      );
      plain = await crypto.subtle.decrypt(
        { name: 'AES-GCM', iv: data.iv, additionalData: encoder.encode(AAD), tagLength: 128 },
        key, data.ciphertext,
      );
      return new TextDecoder('utf-8', { fatal: true }).decode(plain);
    } finally {
      bytes.fill(0);
      if (plain) new Uint8Array(plain).fill(0);
    }
  }

  function waitSeconds(failures) {
    if (!Number.isSafeInteger(failures) || failures < 1) return 0;
    // Saturate before exponentiation can overflow. Timer ticks are always
    // short; this cap is a deadline bound, never a setTimeout duration.
    return Math.min(2 * 5 ** Math.min(failures - 1, 14), MAX_WAIT_SECONDS);
  }

  function loadDeferredScripts(doc) {
    if (deferred.has(doc)) return deferred.get(doc);
    const pending = Array.from(doc.querySelectorAll('script[data-td-encrypted-script]'));
    const result = pending.reduce((previous, node) => previous.then(() => new Promise((resolve) => {
      let url;
      try {
        url = new URL(node.getAttribute('data-td-encrypted-script'), doc.baseURI);
        if (!['http:', 'https:'].includes(url.protocol) || url.origin !== new URL(doc.baseURI).origin ||
            url.username || url.password) return resolve();
      } catch (_) { return resolve(); }
      const script = doc.createElement('script');
      script.src = url.href;
      script.async = false;
      if (node.getAttribute('data-td-encrypted-type') === 'module') script.type = 'module';
      for (const name of ['integrity', 'crossorigin']) {
        const value = node.getAttribute(name);
        if (value) script.setAttribute(name, value);
      }
      // A missing enhancement must not turn an authenticated, readable body
      // into a password error or prevent the following components loading.
      script.onload = script.onerror = () => { node.remove(); resolve(); };
      doc.head.appendChild(script);
    })), Promise.resolve());
    deferred.set(doc, result);
    return result;
  }

  function enhance(root, doc = global.document, win = global) {
    if (root.hasAttribute('data-td-encrypted-ready')) return null;
    root.setAttribute('data-td-encrypted-ready', '');
    const form = root.querySelector('form');
    const input = root.querySelector('[data-td-encrypted-password]');
    const button = root.querySelector('[data-td-encrypted-submit]');
    const status = root.querySelector('[data-td-encrypted-status]');
    const countdown = root.querySelector('[data-td-encrypted-countdown]');
    const body = root.querySelector('[data-td-encrypted-body]');
    const source = root.querySelector('[data-td-encrypted-payload]');
    const labels = JSON.parse(root.querySelector('[data-td-encrypted-labels]').textContent);
    let payload;
    let pending = false;
    let opened = false;
    let failures = 0;
    let deadline = 0;
    let timer = 0;
    const now = () => win.performance.now();
    const label = (key) => labels[key] || '';

    // Install before enabling either control. The password deliberately has
    // no form name, so even a non-enhanced form cannot serialize it.
    form.addEventListener('submit', submit);
    if (!win.crypto?.subtle || !win.isSecureContext) {
      status.textContent = label('unavailable');
      return null;
    }
    try {
      payload = JSON.parse(source.textContent);
      decodePayload(payload);
    } catch (_) {
      status.textContent = label('error');
      return null;
    }
    input.disabled = false;
    button.disabled = false;

    function tick() {
      win.clearTimeout(timer);
      const remaining = Math.max(0, Math.ceil((deadline - now()) / 1000));
      button.disabled = remaining > 0 || pending;
      countdown.textContent = remaining ? ' ' + label('wait').replace('{seconds}', String(remaining)) : '';
      if (remaining) {
        timer = win.setTimeout(tick, Math.min(1000, Math.max(1, deadline - now())));
      }
    }

    async function submit(event) {
      event.preventDefault();
      if (!payload || opened || pending || now() < deadline || input.disabled) return;
      pending = true;
      button.disabled = true;
      input.removeAttribute('aria-invalid');
      form.setAttribute('aria-busy', 'true');
      status.textContent = label('working');
      countdown.textContent = '';
      // Copy once and clear the control before the asynchronous KDF starts.
      const operation = decrypt(payload, input.value, win.crypto);
      input.value = '';
      let html;
      try {
        html = await operation;
      } catch (_) {
        pending = false;
        form.removeAttribute('aria-busy');
        failures = Math.min(failures + 1, 32);
        deadline = now() + waitSeconds(failures) * 1000;
        input.setAttribute('aria-invalid', 'true');
        status.textContent = label('error');
        tick();
        input.focus({ preventScroll: true });
        return;
      }
      opened = true;
      pending = false;
      failures = 0;
      deadline = 0;
      win.clearTimeout(timer);
      // Authenticated HTML comes from the author's Hugo build, not from the
      // entered password. Script elements in this fragment stay inert.
      body.innerHTML = html;
      html = '';
      body.hidden = false;
      form.remove();
      source.remove();
      payload = null;
      root.setAttribute('data-td-encrypted-open', '');
      root.querySelector('[data-td-encrypted-feedback]').classList.add('visually-hidden');
      status.textContent = label('opened');
      body.focus({ preventScroll: true });
      await loadDeferredScripts(doc);
      root.dispatchEvent(new win.CustomEvent('td:content-unlocked', { bubbles: true }));
    }

    return { submit };
  }

  function init(doc = global.document, win = global) {
    return Array.from(doc.querySelectorAll('[data-td-encrypted]'), (root) => enhance(root, doc, win));
  }

  const api = { decodePayload, decrypt, waitSeconds, loadDeferredScripts, enhance, init, AAD, MAX_WAIT_SECONDS };
  if (typeof module === 'object' && module.exports) module.exports = api;
  if (global.document) {
    const start = () => init();
    if (global.document.readyState === 'loading') {
      global.document.addEventListener('DOMContentLoaded', start, { once: true });
    } else start();
  }
})(typeof window !== 'undefined' ? window : globalThis);
