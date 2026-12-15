// Run with the external Playwright environment from web-ui.browser.test.cjs.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { createServer } = require('node:http');
const { chromium } = require('playwright');

test('real browser anchors and negotiated native downloads share a storage path', { timeout: 30000 }, async () => {
  const browser = await chromium.launch({ headless: true,
    ...(process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH } : {}) });
  const servers = [];
  async function serve(handler) {
    const server = createServer(handler);
    servers.push(server);
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
    return `http://127.0.0.1:${server.address().port}`;
  }
  try {
    const page = await browser.newPage();
    const source = readFileSync(__dirname + '/web-ui.js', 'utf8');
    const requests = [], downloads = [];
    const host = await serve((req, res) => {
      res.setHeader('Content-Type', 'text/html');
      res.end(`
        <iframe sandbox="allow-scripts allow-same-origin allow-forms allow-downloads allow-popups" src="${app}/"></iframe>
        <script>
        window.messages = [];
        addEventListener('message', ({data, source, origin}) => {
          if (data.action === 'ready') source.postMessage({type:data.type,action:'probe',nonce:'test',features:['download']},origin);
          if (data.action === 'download') messages.push(data);
        });
        </script>`);
    });
    const app = await serve(async (request, res) => {
      const url = new URL(request.url, app);
      if (url.pathname === '/ui.js') {
        res.setHeader('Content-Type', 'application/javascript');
        return res.end(`(function(trustedParentOrigin){${source}\n})("${host}");`);
      }
      if (url.pathname === '/ui.css') {
        res.setHeader('Content-Type', 'text/css');
        return res.end(readFileSync(__dirname + '/web-ui.css'));
      }
      if (url.pathname === '/__air/download') {
        let body = '';
        for await (const chunk of request) body += chunk;
        requests.push({ data: JSON.parse(body), method: request.method, cookie: request.headers.cookie });
        if (requests.length > 1) {
          res.writeHead(503);
          return res.end('unavailable');
        }
        res.setHeader('X-Airlock-Download-Proof', 'a'.repeat(64));
        return res.end('{"approved":true}');
      }
      if (url.pathname.startsWith('/__air/storage/')) {
        downloads.push([url.pathname + url.search, request.headers.cookie]);
        res.setHeader('Content-Disposition', 'attachment; filename="episode.mkv"');
        return res.end('video');
      }
      res.setHeader('Content-Type', 'text/html');
      res.end(`<!doctype html><link rel="stylesheet" href="/ui.css"><script src="/ui.js"></script>
        <a data-airlock-download download href="/__air/storage/downloads/episode.mkv?download=true">Download</a>
        <script>document.addEventListener('airlock:download', e => window.statuses = [e.detail.status]);</script>`);
    });
    await page.context().addCookies([{ name: 'session', value: 'viewer', url: app, httpOnly: true }]);
    await page.goto(app);
    const [download, status] = await Promise.all([page.waitForEvent('download'), page.evaluate(() => Airlock.downloadFile('/downloads/hello #1.mkv'))]);
    assert.equal(status, 'browser');
    assert.equal(download.suggestedFilename(), 'episode.mkv');
    assert.deepEqual(downloads, [['/__air/storage/downloads/hello%20%231.mkv?download=true', 'session=viewer']]);
    for (const invalid of ['https://other.test/x', '//foreign/x', '/downloads/../secret', '/downloads/a\\b']) {
      await assert.rejects(page.evaluate(value => Airlock.downloadFile(value), invalid), /absolute app storage/);
    }
    await page.goto(host);
    const frame = page.frames()[1];
    await frame.waitForSelector('html[data-airlock-embedded]');
    await frame.click('a');
    await page.waitForFunction(() => messages.length === 1);
    assert.deepEqual(requests, [{ data: { path: '/downloads/episode.mkv', nonce: 'test', requestId: 1 }, method: 'POST', cookie: 'session=viewer' }]);
    await assert.rejects(frame.evaluate(() => Airlock.downloadFile('/downloads/other.mkv')), /already open/);
    await page.evaluate(() => {
      frames[0].postMessage({ type: messages[0].type, action: 'probe', nonce: 'test', features: ['download'] }, document.querySelector('iframe').src);
    });
    const reply = (nonce, requestId, status) => page.evaluate(({ nonce, requestId, status }) => {
      frames[0].postMessage({ type: messages[0].type, action: 'download-result', nonce, requestId, status }, document.querySelector('iframe').src);
    }, { nonce, requestId, status });
    await reply('old', 1, 'accepted');
    await reply('test', 2, 'accepted');
    await reply('test', 1, 'cancelled');
    await frame.waitForFunction(() => window.statuses);
    assert.deepEqual(await frame.evaluate(() => window.statuses), ['cancelled']);
    assert.equal(downloads.length, 1);
    assert.equal(requests.length, 1);
    await frame.click('a');
    const feedback = frame.getByRole('alert');
    await feedback.waitFor({ state: 'visible' });
    assert.equal(await feedback.innerText(), 'Cannot create a secure download link');
    await frame.evaluate(() => document.addEventListener('airlock:download-error', event => {
      event.preventDefault();
      document.body.dataset.handled = event.detail.error.message;
    }, { once: true }));
    await frame.click('a');
    await frame.waitForSelector('body[data-handled]');
    assert.equal(await feedback.count(), 0);
    assert.equal(requests.length, 3);
    assert.equal(downloads.length, 1);
    assert.equal(await page.evaluate(() => messages.length), 1);
  } finally {
    await browser.close();
    servers.forEach(server => server.close());
  }
});
