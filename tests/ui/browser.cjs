'use strict';
// run.py から起動する画面検査。標準出力には固定の検査ID、段階、原因の分類、
// 整数の時間、数字だけの版を書く。書式は run.py の検証と合わせる。
const fs = require('node:fs');
const { chromium, errors } = require('playwright-core');

const LAUNCH_MS = 22000; // Chromeの起動だけに許す上限
const DEADLINE_MS = 35000; // 起動を含む、このプロセスの開始から検査終了までの上限
const WAIT_MS = 4500;
const SETTLE_MS = 200; // 操作の失敗より遅れて届く切断の通知を待つ時間
const DEVICES = ['搬送モーター', '冷却ポンプ', '制御盤', '排気ファン', '乾燥ユニット', '循環ポンプ'];

// 模擬試験では、この2つを固定の時計と記録用の関数へ差し替える。
const io = {
  now: () => performance.now(), // プロセスの開始を起点とする単調時計
  write: line => fs.writeSync(1, line + '\n'),
};

let stage = 'input';
let stageAt = 0;
let failed = false;

const now = () => Math.floor(io.now());

// 失敗を書いた後は、残った処理が何も出力できないようにする。
function write(line) {
  if (!failed) io.write(line);
}

// 原因の分類だけを持つ、この検査自身が起こす中断。
class Stop extends Error {
  constructor(kind) {
    super(kind);
    this.kind = kind;
  }
}

function classify(error) {
  if (error instanceof Stop) return error.kind;
  if (error instanceof errors.TimeoutError || error?.name === 'TimeoutError') return 'timeout';
  return stage === 'launch' ? 'launch-error' : 'error';
}

// 例外の本文には入力値や操作の記録が含まれ得るため、分類、段階、時間だけを1回書く。
function fail(kind, at = now()) {
  process.exitCode = 1;
  if (failed) return;
  failed = true;
  io.write(`STOPPED ${stage} by ${kind} after ${at - stageAt}ms`);
}

async function step(name, action) {
  if (failed) throw new Stop('error');
  stage = name;
  stageAt = now();
  write(`START ${name} at ${stageAt}ms`);
  const result = await action();
  write(`DONE ${name} in ${now() - stageAt}ms`);
  return result;
}

function numericVersion(read) {
  try {
    const version = read();
    return /^\d{1,5}(\.\d{1,5}){1,3}$/.test(version) ? version : 'unknown';
  } catch {
    return 'unknown';
  }
}

function check(id, ok) {
  write((ok ? 'PASS ' : 'FAIL ') + id);
  if (!ok) throw new Stop('check');
}

function readInput() {
  const { origin, password } = JSON.parse(fs.readFileSync(0, 'utf8'));
  if (!/^http:\/\/127\.0\.0\.1:[1-9]\d{0,4}$/.test(origin) || typeof password !== 'string' || !password) {
    throw new Error('input');
  }
  return { origin, password };
}

async function checkOverview(page, width, test) {
  stage = 'overview ' + width;
  await page.setViewportSize({ width, height: width === 1280 ? 900 : 844 });
  await page.evaluate(() => window.scrollTo(0, 0));
  await page.mouse.move(1, 1);
  await page.waitForFunction(w => innerWidth === w, width);
  const seen = await page.evaluate(() => {
    const text = (node, selector) => node.querySelector(selector)?.textContent.replace(/\s+/g, '');
    return {
      width: innerWidth,
      docWidth: document.documentElement.scrollWidth,
      tiles: [...document.querySelectorAll('.tiles dd')].map(el => parseInt(el.textContent, 10)),
      cards: [...document.querySelectorAll('article[data-device]')].map(node => {
        const svg = node.querySelector('.chart svg');
        return {
          id: node.dataset.device,
          name: text(node, 'h3'),
          state: text(node, '.badge'),
          temp: text(node, '.temp'),
          last: text(node, '.reading dd'),
          clock: node.querySelector('.reading dd').title,
          graph: svg.getAttribute('aria-label'),
          line: svg.querySelector('.line').getAttribute('d').includes('L'),
          visible: svg.getBoundingClientRect().width > 0,
        };
      }),
    };
  });
  const { cards } = seen;
  test('viewport', seen.width === width && seen.docWidth <= width);
  test('tiles', seen.tiles.join(',') === '5,1,0,0');
  test('names', cards.length === 6 && cards.every((c, i) => c.id === 'D-0' + (i + 1) && c.name === DEVICES[i]));
  test('states', cards.every((c, i) => c.state === (i === 1 ? '警告' : '正常')));
  test('readings', cards.every(c =>
    /^\d+\.\d℃$/.test(c.temp) && /^\d{1,2}:\d\d:\d\d$/.test(c.clock) && c.last.endsWith('前')));
  test('graphs', cards.every(c => c.visible && c.line && c.graph.includes(c.name) && c.graph.includes(c.temp)));
}

async function checkLists(page, width, test) {
  stage = 'list ' + width;
  for (let i = 0; i < 6; i++) {
    const card = page.locator('article[data-device]').nth(i);
    await card.locator('summary').click();
    await card.locator('.values tbody tr').first().waitFor();
    // SSEの更新をまたがないよう、件数・表・グラフを1回の評価で読む。
    const list = await card.evaluate(node => {
      const rows = [...node.querySelectorAll('.values tbody tr')].map(tr => [...tr.cells].map(td => td.textContent));
      const temp = node.querySelector('.temp').textContent.replace(/\s+/g, '');
      return {
        count: rows.length,
        expected: Number(node.querySelector('summary').textContent.match(/\d+/)[0]),
        latestOK: rows[0][1] === temp &&
          node.querySelector('.note').textContent.includes(rows[0][0]) &&
          node.querySelector('.chart svg').getAttribute('aria-label').includes(temp),
        formatOK: rows.every(([time, value]) => /^\d{1,2}:\d\d:\d\d$/.test(time) && /^\d+\.\d℃$/.test(value)),
      };
    });
    test('list ' + (i + 1), list.count >= 2 && list.count === list.expected && list.latestOK && list.formatOK);
    await card.locator('summary').click();
  }
}

async function checkHistory(page, width, test, until) {
  stage = 'history ' + width;
  const history = page.locator('.history');
  const rows = history.locator('tbody tr');
  const rowCount = count => until(n => document.querySelectorAll('.history tbody tr').length === n, count);
  const readEvents = () => rows.evaluateAll(list => list.map(tr => ({
    kind: tr.dataset.event,
    device: tr.cells[1].textContent,
    state: tr.cells[2].textContent,
    desc: tr.cells[3].textContent,
  })));

  await rowCount(6);
  const events = await readEvents();
  test('six events', events.length === 6 && DEVICES.every((name, i) => events.some(e =>
    e.kind === 'started' && e.device.includes(name) && e.device.includes('D-0' + (i + 1)) &&
    e.state.includes(i === 1 ? '警告' : '正常') && e.desc.includes('受信を開始'))));

  const select = history.locator('select');
  await select.selectOption('D-02');
  await rowCount(1);
  const filtered = await readEvents();
  test('filter', filtered.length === 1 && filtered[0].device.includes('D-02'));
  await select.selectOption('');
  await rowCount(6);
  test('restore', await rows.count() === 6);

  const wrap = history.locator('.table-wrap');
  await wrap.scrollIntoViewIfNeeded();
  if (width === 390) {
    await wrap.focus();
    await page.keyboard.press('ArrowRight');
    await until(() => document.querySelector('.history .table-wrap').scrollLeft > 0);
    const table = await wrap.evaluate(n => ({ client: n.clientWidth, scroll: n.scrollWidth, offset: n.scrollLeft }));
    test('scroll', table.scroll > table.client && table.offset > 0);
  }
  test('live', await page.locator('.connection.live').isVisible());
}

async function suite(browser, { origin, password }, lost) {
  let blocked = 0;
  let errors = 0;
  let sseOK = 0;
  const context = await step('context', () => browser.newContext({
    serviceWorkers: 'block',
    locale: 'ja-JP',
    timezoneId: 'Asia/Tokyo',
    deviceScaleFactor: 1,
    viewport: { width: 1280, height: 900 },
    colorScheme: 'light',
  }));
  await step('route', async () => {
    await context.route('**/*', route => {
      if (new URL(route.request().url()).origin !== origin) {
        blocked++;
        return route.abort();
      }
      return route.continue();
    });
    // 製品はSSEだけを使うため、WebSocketは接続先を問わず接続前に遮断する。
    await context.routeWebSocket(/.*/, socket => {
      blocked++;
      return socket.close();
    });
  });
  const page = await step('page', () => context.newPage());
  page.setDefaultTimeout(WAIT_MS);
  page.on('crash', lost);
  page.on('pageerror', () => errors++);
  page.on('response', response => {
    if (response.url() === origin + '/api/events' && response.status() === 200) sseOK++;
  });
  // 期限切れを含む待機の失敗は、すべて例外のまま伝えて不合格にする。
  const until = (condition, arg, timeout = WAIT_MS) =>
    page.waitForFunction(condition, arg, { timeout });

  await step('open', async () => {
    await page.goto(origin + '/', { waitUntil: 'domcontentloaded' });
    check('login page', await page.title() === 'IoTデバイス監視デモ');
  });

  await step('login', async () => {
    await page.getByLabel('ユーザー名', { exact: true }).fill('viewer');
    await page.getByLabel('パスワード', { exact: true }).fill(password);
    await page.getByRole('button', { name: 'ログイン', exact: true }).click();
    await page.locator('.connection.live').waitFor({ timeout: 8000 });
    check('viewer', (await page.locator('.user').innerText()).includes('閲覧者'));
  });

  const cards = page.locator('article[data-device]');
  await step('live', async () => {
    const readCounts = () => cards.evaluateAll(nodes =>
      nodes.map(node => Number(node.querySelector('summary')?.textContent.match(/\d+/)?.[0])));
    // 起動直後なので、6台の最初の測定が画面へ届くまで待つ。
    await until(() => {
      const nodes = [...document.querySelectorAll('article[data-device]')];
      return nodes.length === 6 &&
        nodes.every(node => Number(node.querySelector('summary')?.textContent.match(/\d+/)?.[0]) > 0);
    });
    const before = await readCounts();
    check('six live cards', before.length === 6 && before.every(n => n > 0));
    await until(old => {
      const nodes = [...document.querySelectorAll('article[data-device] summary')];
      return nodes.length === 6 &&
        nodes.every((node, i) => Number(node.textContent.match(/\d+/)?.[0]) > Math.max(1, old[i]));
    }, before, 6800);
    const after = await readCounts();
    check('SSE and 6 histories advancing', sseOK > 0 && after.length === 6 && after.every((n, i) => n > before[i]));
  });

  for (const width of [1280, 390]) {
    const test = (name, ok) => check(width + ' ' + name, ok);
    await step('overview ' + width, () => checkOverview(page, width, test));
    await step('list ' + width, () => checkLists(page, width, test));
    await step('history ' + width, () => checkHistory(page, width, test, until));
  }

  await step('logout', async () => {
    await page.getByRole('button', { name: 'ログアウト', exact: true }).click();
    await page.getByRole('button', { name: 'ログイン', exact: true }).waitFor();
    check('signed out', await cards.count() === 0);
    check('no external page requests or errors', errors === 0 && blocked === 0);
  });
  return context;
}

// launch は毎回新しい一時プロファイルを使い、終了時に消す。
async function launchChrome() {
  return chromium.launch({
    channel: 'chrome',
    headless: true,
    timeout: LAUNCH_MS,
    args: [
      '--disable-background-networking',
      '--disable-component-update',
      '--disable-sync',
      '--disable-default-apps',
      '--no-first-run',
      '--no-proxy-server',
      '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1',
      '--disable-extensions',
      '--disable-domain-reliability',
      '--disable-breakpad',
    ],
  });
}

// read と launch（Promiseを返す関数）は、模擬試験のときだけ差し替える。
async function main({ read = readInput, launch = launchChrome } = {}) {
  let launching;
  let closing = false;
  let interrupt;
  const interrupted = new Promise((_, reject) => {
    interrupt = kind => reject(new Stop(kind));
  });
  const lost = () => {
    if (!closing) interrupt('disconnected');
  };
  const timer = setTimeout(interrupt, Math.max(1, DEADLINE_MS - io.now()), 'deadline');

  const work = async () => {
    write('VERSION playwright ' + numericVersion(() => require('playwright-core/package.json').version));
    const input = await step('input', read);
    const browser = await step('launch', () => (launching = launch()));
    browser.on('disconnected', lost);
    write('VERSION chrome ' + numericVersion(() => browser.version()));
    const context = await suite(browser, input, lost);
    await step('close', async () => {
      await context.close();
      closing = true;
      await browser.close();
      launching = undefined;
    });
  };

  try {
    await Promise.race([work(), interrupted]);
  } catch (error) {
    const at = now();
    clearTimeout(timer);
    let kind = classify(error);
    if (kind === 'error') {
      const settled = new Promise(resolve => setTimeout(resolve, SETTLE_MS, kind));
      kind = await Promise.race([interrupted, settled]).catch(classify);
    }
    fail(kind, at); // 後始末が失敗しても残るよう、閉じる前に書く
  } finally {
    clearTimeout(timer);
    closing = true;
    // 起動の途中で中断した場合も、開いたChromeを必ず閉じる。
    const browser = await launching?.catch(() => undefined);
    await browser?.close();
  }
}

if (require.main === module) {
  const failWith = error => fail(classify(error));
  process.on('uncaughtException', failWith);
  process.on('unhandledRejection', failWith);
  main().catch(failWith);
}

module.exports = { Stop, check, classify, fail, io, main, numericVersion, step };
