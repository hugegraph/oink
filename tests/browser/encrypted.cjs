'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('playwright');
const http = require('node:http');

// Optional browser acceptance test. Playwright and Chromium are development
// tools only: neither is required by the theme, helper, or ordinary test job.
// Usage: OINK_CHROME=/path/to/chrome node tests/browser/encrypted.cjs \
//        PUBLIC_DIR /blog/protected/ [public-fixture-password]
// A URL may replace PUBLIC_DIR ARTICLE_PATH. OINK_SCREENSHOTS optionally saves
// light, dark/mobile, retry and unlocked evidence outside the source tree.
// bin/check-encrypted.py --fixture DIR creates the bilingual article with a
// Go code fence, KaTeX and two tabs. Use its synthetic fixture password only.
const target = process.argv[2];
if (!target) throw Error('Pass URL or PUBLIC_DIR ARTICLE_PATH [public-fixture-password].');
const local = !/^https?:/.test(target);
const password = process.argv[local ? 4 : 3] || 'demo';
let url = target;
let server;
const screenshotDir = process.env.OINK_SCREENSHOTS;
const executablePath = process.env.OINK_CHROME;
const wrong = 'OINK_RUNTIME_WRONG_7a9ca';

(async () => {
 if (local) {
  const base=path.resolve(target);
  const types={'.html':'text/html','.js':'text/javascript','.css':'text/css','.json':'application/json','.svg':'image/svg+xml','.png':'image/png','.woff2':'font/woff2','.wasm':'application/wasm'};
  server=http.createServer((req,res)=>{
   try{
    const pathname=decodeURIComponent(new URL(req.url,'http://localhost').pathname);
    let file=path.resolve(base,'.'+pathname);
    if(!file.startsWith(base+path.sep)&&file!==base){res.writeHead(403).end();return;}
    if(fs.statSync(file).isDirectory())file=path.join(file,'index.html');
    res.setHeader('Content-Type',types[path.extname(file)]||'application/octet-stream');
    res.end(fs.readFileSync(file));
   }catch(_){res.writeHead(404).end();}
  });
  await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
  url='http://127.0.0.1:'+server.address().port+(process.argv[3]||'/blog/private/');
 }
 const browser = await chromium.launch({executablePath, headless:true});
 const context = await browser.newContext({ viewport:{width:1280,height:900} });
 const page = await context.newPage();
 await page.clock.install({time: new Date('2026-01-01T00:00:00Z')});
 const errors = [];
 const requests = [];
 page.on('pageerror', e => errors.push(e.message));
 page.on('request', request => requests.push({url:request.url(),body:request.postData()||''}));
 const root = page.locator('[data-td-encrypted]');
 const input = page.locator('[data-td-encrypted-password]');
 const button = page.locator('[data-td-encrypted-submit]');
 const body = page.locator('[data-td-encrypted-body]');
 const status = page.locator('[data-td-encrypted-status]');
 const countdown = page.locator('[data-td-encrypted-countdown]');
 async function shot(name, surface = page) {
  if (!screenshotDir) return;
  fs.mkdirSync(screenshotDir, {recursive:true});
  await surface.screenshot({path:path.join(screenshotDir,name+'.png'),fullPage:false});
 }
 await page.goto(url, {waitUntil:'networkidle'});
 assert.equal(await root.count(),1);
 await button.waitFor({state:'visible'});
 await page.waitForFunction(() => !document.querySelector('[data-td-encrypted-submit]').disabled);
 assert.equal(await body.isVisible(), false);
 assert.equal(await body.innerHTML(), '');
 assert.equal(await input.getAttribute('name'), null);
 await shot('encrypted-desktop-light');
 // Keep the retry deadline independent of screenshots and machine speed.
 await page.clock.pauseAt(new Date('2026-01-01T01:00:00Z'));
 await input.fill(wrong);
 await input.press('Enter');
 await page.locator('[data-td-encrypted-password][aria-invalid="true"]').waitFor();
 assert.equal(await input.inputValue(), '');
 assert.equal(await button.isDisabled(),true);
 assert.equal(await body.innerHTML(),'');
 assert.ok(await status.textContent());
 assert.match(await countdown.textContent(), /2/);
 assert.equal(await countdown.getAttribute('aria-live'), 'off');
 await page.evaluate(() => {
  window.encryptedStatusUpdates = 0;
  new MutationObserver(() => { window.encryptedStatusUpdates += 1; }).observe(
   document.querySelector('[data-td-encrypted-status]'), {childList:true,characterData:true,subtree:true});
 });
 // Attempts during the countdown cannot bypass the disabled button via Enter.
 await input.fill(password);
 await input.press('Enter');
 assert.equal(await body.innerHTML(),'');
 await shot('encrypted-wrong-password');
 await page.clock.runFor(1999);
 assert.equal(await button.isDisabled(),true);
 assert.equal(await body.innerHTML(),'');
 await page.clock.runFor(1);
 assert.equal(await button.isDisabled(),false);
 assert.equal(await countdown.textContent(),'');
 assert.equal(await page.evaluate(() => window.encryptedStatusUpdates),0);
 await page.clock.resume();
 const start = performance.now();
 await input.press('Enter');
 await body.waitFor({state:'visible'});
 assert.ok((await body.innerHTML()).length > 0);
 const unlockMs = performance.now()-start;
 assert.equal(await page.locator('[data-td-encrypted-password]').count(),0);
 assert.equal(await page.locator('[data-td-encrypted-payload]').count(),0);
 assert.equal(await root.getAttribute('data-td-encrypted-open'),'');
 // Reuse the ordinary content root's typography, including preset selectors.
 const headingStyles = await body.evaluate(element => {
  const comparison = document.createElement('div');
  comparison.className = 'td-content';
  comparison.innerHTML = element.innerHTML;
  element.closest('.td-shell-article').appendChild(comparison);
  const sample = root => Array.from(root.querySelectorAll('h2,h3'), heading => {
   const style = getComputedStyle(heading);
   return ['marginTop','marginBottom','fontSize','paddingTop','backgroundImage'].map(key => style[key]);
  });
  const preset = document.documentElement.getAttribute('data-td-preset');
  const results = ['paper','ink','github'].map(value => {
   document.documentElement.setAttribute('data-td-preset', value);
   return {actual:sample(element),expected:sample(comparison)};
  });
  if (preset === null) document.documentElement.removeAttribute('data-td-preset');
  else document.documentElement.setAttribute('data-td-preset', preset);
  comparison.remove();
  return results;
 });
 for (const sample of headingStyles) {
  assert.ok(sample.actual.length, 'fixture must include a decrypted heading');
  assert.deepEqual(sample.actual, sample.expected);
 }
 // The real theme's deferred enhancements must initialize after decryption.
 await page.locator('[data-td-tabs-ready]').waitFor({state:'visible'});
 await page.locator('[data-td-code-copy]').first().waitFor({state:'visible'});
 assert.ok(await body.locator('.katex').count());
 await body.getByRole('tab').nth(1).click();
 assert.equal(await body.getByRole('tab').nth(1).getAttribute('aria-selected'),'true');
 assert.equal(await body.getByRole('tabpanel',{includeHidden:true}).nth(1).isVisible(),true);
 await body.getByRole('tab').first().click();
 await shot('encrypted-unlocked');
 assert.ok(requests.every(r => !r.url.includes(wrong) && !r.body.includes(wrong)), 'wrong password leaked into a request');
 assert.ok(requests.every(r => !r.url.includes(encodeURIComponent(password)) && !r.body.includes(password)), 'password leaked into a request');
 const storage = await page.evaluate(()=>({local:{...localStorage},session:{...sessionStorage}}));
 assert.ok(!JSON.stringify(storage).includes(password), 'password leaked into storage');
 assert.ok(!page.url().includes(encodeURIComponent(password)), 'password leaked into the URL');
 await page.reload({waitUntil:'networkidle'});
 assert.equal(await body.isVisible(),false);
 assert.equal(await body.innerHTML(),'');
 assert.equal(await input.inputValue(),'');
 // Two successive unlocks share the deferred scripts, but each new body
 // must still receive component initialization.
 const multiple = await context.newPage();
 multiple.on('pageerror', e => errors.push(e.message));
 await multiple.addInitScript(() => {
  document.addEventListener('DOMContentLoaded', () => {
   const source = document.querySelector('[data-td-encrypted]');
   const copy = source.cloneNode(true);
   const ids = new Map();
   for (const item of copy.querySelectorAll('[id]')) {
    ids.set(item.id, item.id + '-second');
    item.id += '-second';
   }
   for (const item of copy.querySelectorAll('[for],[aria-labelledby],[aria-describedby]')) {
    for (const name of ['for', 'aria-labelledby', 'aria-describedby']) {
     if (item.hasAttribute(name)) item.setAttribute(name, item.getAttribute(name).split(' ').map(value => ids.get(value) || value).join(' '));
    }
   }
   source.after(copy);
  }, {once:true});
 });
 await multiple.goto(url, {waitUntil:'networkidle'});
 const fragments = multiple.locator('[data-td-encrypted]');
 assert.equal(await fragments.count(), 2);
 for (const index of [0, 1]) {
  const fragment = fragments.nth(index);
  await fragment.locator('[data-td-encrypted-password]').fill(password);
  await fragment.locator('[data-td-encrypted-submit]').click();
  await fragment.locator('[data-td-tabs-ready]').waitFor({timeout:5000});
  const tab = fragment.getByRole('tab').nth(1);
  await tab.click();
  assert.equal(await tab.getAttribute('aria-selected'), 'true');
  assert.equal(await fragment.getByRole('tabpanel', {includeHidden:true}).nth(1).isVisible(), true);
  if (index === 0) assert.equal(await fragments.nth(1).locator('[data-td-encrypted-body]').innerHTML(), '');
 }
 await multiple.close();
 // CSS size and mode checks use the actual built theme, not a replica.
 const mobile = await browser.newContext({viewport:{width:390,height:844},colorScheme:'dark',isMobile:true,hasTouch:true});
 const mobilePage=await mobile.newPage();
 mobilePage.on('pageerror', e => errors.push(e.message));
 await mobilePage.goto(url,{waitUntil:'networkidle'});
 assert.equal(await mobilePage.evaluate(()=>document.documentElement.getAttribute('data-bs-theme')),'dark');
 assert.equal(await mobilePage.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),true);
 const dims=await mobilePage.locator('[data-td-encrypted-submit]').boundingBox();
 assert.ok(dims.height>=44);
 await shot('encrypted-mobile-dark',mobilePage);
 // A translation opens as another protected document in the bilingual reader.
 await page.locator('[data-td-compare-open]').click();
 const frames=page.locator('iframe[data-td-compare-frame]');
 await frames.nth(1).waitFor();
 const left=await frames.nth(0).elementHandle().then(e=>e.contentFrame());
 const right=await frames.nth(1).elementHandle().then(e=>e.contentFrame());
 await left.waitForSelector('[data-td-encrypted-password]:not([disabled])');
 await right.waitForSelector('[data-td-encrypted-password]:not([disabled])');
 assert.equal(await left.locator('[data-td-encrypted-body]').innerHTML(),'');
 assert.equal(await right.locator('[data-td-encrypted-body]').innerHTML(),'');
 assert.match(await right.locator('form').innerText(),/密码/);
 await left.locator('[data-td-encrypted-password]').fill(password);
 await left.locator('[data-td-encrypted-submit]').click();
 await left.locator('[data-td-encrypted-body]').waitFor({state:'visible'});
 assert.equal(await right.locator('[data-td-encrypted-body]').innerHTML(),'');
 await right.locator('[data-td-encrypted-password]').fill(password);
 await right.locator('[data-td-encrypted-submit]').click();
 await right.locator('[data-td-encrypted-body]').waitFor({state:'visible'});
 assert.ok((await right.locator('[data-td-encrypted-body]').innerText()).trim().length > 0);
 assert.equal(await body.innerHTML(),'');
 await page.locator('[data-td-compare-close]').click();
 // Corrupt ciphertext remains locked even when the password is correct.
 await page.route('**/*', async route => {
  if (route.request().isNavigationRequest() && route.request().url() === url) {
   const response=await route.fetch();
   const html=await response.text();
   const changed=html.replace(/(data-td-encrypted-payload[^>]*>)([\s\S]*?)(<\/script>)/, (_m,a,json,z)=>{
    const p=JSON.parse(json); p.ciphertext=(p.ciphertext[0]==='A'?'B':'A')+p.ciphertext.slice(1); return a+JSON.stringify(p)+z;
   });
   assert.notEqual(changed,html);
   await route.fulfill({response,body:changed});
  } else await route.continue();
 });
 await page.goto(url,{waitUntil:'networkidle'});
 await input.fill(password);
 await input.press('Enter');
 await page.waitForFunction(()=>document.querySelector('[data-td-encrypted-password]').getAttribute('aria-invalid')==='true');
 assert.equal(await body.innerHTML(),'');
 const noJS=await browser.newContext({javaScriptEnabled:false,viewport:{width:390,height:844}});
 const noJSPage=await noJS.newPage();
 await noJSPage.goto(url,{waitUntil:'networkidle'});
 assert.equal(await noJSPage.locator('[data-td-encrypted-body]').isVisible(),false);
 assert.equal(await noJSPage.locator('[data-td-encrypted-body]').innerHTML(),'');
 assert.equal(await noJSPage.locator('[data-td-encrypted-password]').isDisabled(),true);
 assert.equal(await noJSPage.locator('[data-td-encrypted-submit]').isDisabled(),true);
 assert.ok(await noJSPage.locator('noscript').innerText());
 assert.deepEqual(errors,[]);
 console.log(JSON.stringify({browser:await browser.version(),url,checks:['locked','keyboard','wrong-password','2s-backoff','blocked-resubmit','quiet-countdown','correct-password','content-heading-styles','deferred-code-copy','tabs','math','refresh','sequential-forms-tabs','no-url-network-storage-password','mobile-dark-no-overflow','44px-target','independent-bilingual-iframe-passwords','inherited-translation-password','tamper','no-js'],unlock_ms:Math.round(unlockMs),screenshot_dir:screenshotDir||null},null,2));
 await browser.close();
 if(server) await new Promise(resolve=>server.close(resolve));
})().catch(e=>{console.error(e);process.exit(1)});
