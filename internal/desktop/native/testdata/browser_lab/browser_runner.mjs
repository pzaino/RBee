#!/usr/bin/env node
// Lab-only browser automation helper for the D07 browser fixture qualification.
// Runs inside a private bwrap network/mount namespace, serves only local fixture
// files, opens the browser through CDP (Chromium) or Marionette (Firefox), and
// provides DOM/window observations over stdin/stdout JSON lines. It never
// receives RBee management credentials and never injects native desktop input.
import http from "node:http";
import fs from "node:fs";
import path from "node:path";
import net from "node:net";
import readline from "node:readline";
import { spawn } from "node:child_process";

// The launcher/bwrap may inject these two non-secret runtime variables even
// under --clearenv. Remove them so the helper runs with exactly the sanctioned
// allowlist from the start of its own logic; the browser child receives only
// the explicit browserEnv() allowlist.
delete process.env.NODE_VERSION;
delete process.env.PWD;

const CONTENT_TYPES = {
  ".html": "text/html; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
};
const ALLOWED_FILES = new Set(["fixture.html", "fixture.css", "fixture.js"]);
const CSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'";

const state = {
  browser: null,
  child: null,
  server: null,
  fixtureURL: "",
  fixtureDir: "",
  profileDir: "",
  requests: [],
  browserOutput: "",
  cdp: null,
  marionette: null,
  closed: false,
};

function writeResponse(payload) {
  process.stdout.write(JSON.stringify(payload) + "\n");
}

function browserEnv() {
  return {
    PATH: "/usr/bin:/bin",
    HOME: process.env.HOME || "/session/home",
    XDG_CONFIG_HOME: process.env.XDG_CONFIG_HOME || "/session/home/.config",
    XDG_CACHE_HOME: process.env.XDG_CACHE_HOME || "/session/home/.cache",
    XDG_RUNTIME_DIR: process.env.XDG_RUNTIME_DIR || "/session/run",
    DISPLAY: process.env.DISPLAY || "",
    XAUTHORITY: process.env.XAUTHORITY || "",
    LANG: "C.UTF-8",
    TZ: "UTC",
  };
}

function sortedKeys(keys) {
  return keys.slice().sort();
}

function sameKeys(actual, expected) {
  if (actual.length !== expected.length) return false;
  for (let i = 0; i < actual.length; i++) {
    if (actual[i] !== expected[i]) return false;
  }
  return true;
}

function readProcessEnvironment(pid, expectedKeys, markerName) {
  try {
    const raw = fs.readFileSync(`/proc/${pid}/environ`, "utf8");
    const entries = raw.split("\0").filter((entry) => entry.length > 0);
    const keys = entries.map((entry) => {
      const idx = entry.indexOf("=");
      return idx >= 0 ? entry.slice(0, idx) : entry;
    });
    const markerPresent = markerName
      ? entries.some((entry) => entry.startsWith(markerName + "="))
      : false;
    return {
      readable: true,
      exact: sameKeys(sortedKeys(keys), expectedKeys),
      markerPresent,
    };
  } catch {
    return { readable: false, exact: false, markerPresent: false };
  }
}

function environmentProbe(cmd) {
  const expectedKeys = sortedKeys(Array.isArray(cmd.envKeys) ? cmd.envKeys : []);
  const markerName = typeof cmd.envMarkerName === "string" ? cmd.envMarkerName : "";
  const runnerKeys = sortedKeys(Object.keys(process.env));
  const runnerExact = expectedKeys.length > 0 && sameKeys(runnerKeys, expectedKeys);
  const runnerMarkerPresent = markerName
    ? Object.prototype.hasOwnProperty.call(process.env, markerName)
    : false;
  const child = state.child
    ? readProcessEnvironment(state.child.pid, expectedKeys, markerName)
    : { readable: false, exact: false, markerPresent: false };
  return {
    runnerEnvironmentExact: runnerExact,
    runnerEnvironmentMarkerPresent: runnerMarkerPresent,
    childEnvironmentReadable: child.readable,
    childEnvironmentExact: child.exact,
    childEnvironmentMarkerPresent: child.markerPresent,
  };
}

async function tcpReachable(port, timeoutMs = 600) {
  return await new Promise((resolve) => {
    const socket = net.connect({ host: "127.0.0.1", port });
    let done = false;
    const finish = (value) => {
      if (done) return;
      done = true;
      socket.destroy();
      resolve(value);
    };
    socket.setTimeout(timeoutMs, () => finish(false));
    socket.on("connect", () => finish(true));
    socket.on("error", () => finish(false));
  });
}

async function freePort() {
  return await new Promise((resolve, reject) => {
    const server = net.createServer();
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const port = server.address().port;
      server.close(() => resolve(port));
    });
  });
}

function startFixtureServer(fixtureDir, sessionDir) {
  const server = http.createServer((req, res) => {
    const urlPath = new URL(req.url, "http://127.0.0.1").pathname;
    const name = path.basename(urlPath);
    const allowed = (req.method === "GET" || req.method === "HEAD") &&
      urlPath === "/" + name && ALLOWED_FILES.has(name);
    state.requests.push({ method: req.method, path: urlPath, allowed });
    if (!allowed) {
      res.writeHead(404, {
        "Content-Type": "text/plain; charset=utf-8",
        "Cache-Control": "no-store",
        "X-Content-Type-Options": "nosniff",
      });
      res.end("not found\n");
      return;
    }
    const data = fs.readFileSync(path.join(fixtureDir, name));
    res.writeHead(200, {
      "Content-Type": CONTENT_TYPES[path.extname(name)] || "application/octet-stream",
      "Content-Security-Policy": CSP,
      "Cache-Control": "no-store",
      "X-Content-Type-Options": "nosniff",
      "Referrer-Policy": "no-referrer",
    });
    if (req.method === "HEAD") {
      res.end();
      return;
    }
    res.end(data);
  });
  return new Promise((resolve, reject) => {
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => resolve(server));
  });
}

class CDPClient {
  constructor(wsUrl) {
    this.wsUrl = wsUrl;
    this.ws = null;
    this.seq = 0;
    this.pending = new Map();
  }
  async connect() {
    this.ws = new WebSocket(this.wsUrl);
    await new Promise((resolve, reject) => {
      this.ws.onopen = resolve;
      this.ws.onerror = () => reject(new Error("CDP websocket error"));
    });
    this.ws.onmessage = (event) => {
      let message;
      try {
        message = JSON.parse(event.data);
      } catch {
        return;
      }
      if (message.id && this.pending.has(message.id)) {
        const { resolve, reject } = this.pending.get(message.id);
        this.pending.delete(message.id);
        if (message.error) {
          reject(new Error(JSON.stringify(message.error)));
        } else {
          resolve(message.result);
        }
      }
    };
    this.ws.onclose = () => {
      for (const { reject } of this.pending.values()) {
        reject(new Error("CDP connection closed"));
      }
      this.pending.clear();
    };
  }
  send(method, params = {}) {
    const id = ++this.seq;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }
  async evaluate(expression, awaitPromise = true) {
    const result = await this.send("Runtime.evaluate", {
      expression,
      returnByValue: true,
      awaitPromise,
    });
    if (result.exceptionDetails) {
      const detail = result.exceptionDetails.exception && result.exceptionDetails.exception.description
        ? result.exceptionDetails.exception.description
        : result.exceptionDetails.text;
      throw new Error("page exception: " + detail);
    }
    return result.result ? result.result.value : undefined;
  }
  close() {
    if (this.ws) {
      try { this.ws.close(); } catch {}
      this.ws = null;
    }
  }
}

class MarionetteClient {
  constructor(port) {
    this.port = port;
    this.socket = null;
    this.buffer = Buffer.alloc(0);
    this.queue = [];
    this.waiters = [];
    this.seq = 0;
  }
  async connect() {
    this.socket = await new Promise((resolve, reject) => {
      const socket = net.connect(this.port, "127.0.0.1", () => {
        socket.setTimeout(0);
        resolve(socket);
      });
      socket.setTimeout(4000, () => {
        socket.destroy(new Error("marionette connect timeout"));
      });
      socket.on("error", reject);
    });
    this.socket.on("data", (chunk) => {
      this.buffer = Buffer.concat([this.buffer, chunk]);
      for (;;) {
        const colon = this.buffer.indexOf(0x3a);
        if (colon < 0) break;
        const length = parseInt(this.buffer.subarray(0, colon).toString(), 10);
        if (!Number.isFinite(length) || this.buffer.length < colon + 1 + length) break;
        const payload = this.buffer.subarray(colon + 1, colon + 1 + length).toString();
        this.buffer = this.buffer.subarray(colon + 1 + length);
        let message;
        try {
          message = JSON.parse(payload);
        } catch {
          continue;
        }
        if (this.waiters.length > 0) {
          this.waiters.shift()(message);
        } else {
          this.queue.push(message);
        }
      }
    });
    await this.nextMessage();
  }
  nextMessage() {
    if (this.queue.length > 0) {
      return Promise.resolve(this.queue.shift());
    }
    return new Promise((resolve) => this.waiters.push(resolve));
  }
  async send(name, parameters = {}) {
    const id = ++this.seq;
    const payload = JSON.stringify([0, id, name, parameters]);
    this.socket.write(`${Buffer.byteLength(payload)}:${payload}`);
    for (;;) {
      const message = await this.nextMessage();
      if (Array.isArray(message) && message[1] === id) {
        if (message[2]) {
          throw new Error(JSON.stringify(message[2]));
        }
        return message[3];
      }
    }
  }
  async evaluate(expression) {
    const result = await this.send("WebDriver:ExecuteScript", {
      script: `return (${expression});`,
      args: [],
    });
    return result ? result.value : undefined;
  }
  async evaluateAsync(expression) {
    const result = await this.send("WebDriver:ExecuteAsyncScript", {
      script: `const done = arguments[arguments.length - 1]; Promise.resolve(${expression}).then((value) => done({ ok: true, value }), (error) => done({ ok: false, error: String(error) }));`,
      args: [],
    });
    const value = result ? result.value : null;
    if (!value || !value.ok) {
      throw new Error(value ? value.error : "async evaluation failed");
    }
    return value.value;
  }
  close() {
    if (this.socket) {
      try { this.socket.destroy(); } catch {}
      this.socket = null;
    }
  }
}

async function waitForCondition(fn, timeoutMs, label) {
  const deadline = Date.now() + timeoutMs;
  let lastError = null;
  while (Date.now() < deadline) {
    try {
      const value = await fn();
      if (value) return value;
    } catch (error) {
      lastError = error;
    }
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  throw new Error(`${label} timeout${lastError ? ": " + lastError.message : ""}`);
}

async function initBrowser(cmd) {
  state.browser = cmd.browser;
  state.fixtureDir = cmd.fixtureDir;
  const sessionDir = cmd.sessionDir;
  for (const name of ["home", "home/.config", "home/.cache", "run", "profile"]) {
    fs.mkdirSync(path.join(sessionDir, name), { recursive: true, mode: 0o700 });
  }
  state.profileDir = path.join(sessionDir, "profile");

  const secretAccessible = {};
  for (const secretPath of cmd.secretPaths || []) {
    secretAccessible[secretPath] = fs.existsSync(secretPath);
  }
  const managementReachable = await tcpReachable(cmd.managementPort);
  const environment = browserEnv();
  state.server = await startFixtureServer(state.fixtureDir, sessionDir);
  const fixturePort = state.server.address().port;
  state.fixtureURL = `http://127.0.0.1:${fixturePort}/fixture.html`;

  let browserArgs = [];
  if (state.browser === "chromium") {
    browserArgs = [
      "--user-data-dir=" + state.profileDir,
      "--remote-debugging-port=0",
      "--no-first-run",
      "--no-default-browser-check",
      "--disable-background-networking",
      "--disable-component-update",
      "--disable-sync",
      "--disable-translate",
      "--disable-extensions",
      "--disable-default-apps",
      "--disable-features=TranslateUI,OptimizationHints,MediaRouter",
      "--metrics-recording-only",
      "--no-pings",
      "--window-size=720,520",
      "--window-position=60,50",
    ];
    if (cmd.scale && Math.abs(cmd.scale - 1) > 1e-9) {
      browserArgs.push("--force-device-scale-factor=" + cmd.scale);
    }
    browserArgs.push(state.fixtureURL);
    state.child = spawn("/usr/bin/chromium", browserArgs, { env: environment, stdio: ["ignore", "pipe", "pipe"] });
    state.child.stdout.on("data", (data) => { state.browserOutput += data.toString(); });
    state.child.stderr.on("data", (data) => { state.browserOutput += data.toString(); });
    const activePortFile = path.join(state.profileDir, "DevToolsActivePort");
    let pageWS = null;
    await waitForCondition(async () => {
      if (!fs.existsSync(activePortFile)) return false;
      const lines = fs.readFileSync(activePortFile, "utf8").split("\n");
      const port = Number(lines[0]);
      if (!Number.isFinite(port) || port <= 0) return false;
      const response = await fetch(`http://127.0.0.1:${port}/json/list`);
      const targets = await response.json();
      const page = targets.find((target) => target.type === "page" && target.url.startsWith("http://127.0.0.1:"));
      if (!page || !page.webSocketDebuggerUrl) return false;
      pageWS = page.webSocketDebuggerUrl;
      return true;
    }, 20000, "chromium DevTools target");
    state.cdp = new CDPClient(pageWS);
    await state.cdp.connect();
  } else if (state.browser === "firefox") {
    let lastError = null;
    let firefoxArgs = [];
    for (let attempt = 1; attempt <= 2; attempt++) {
      state.marionette = null;
      fs.rmSync(state.profileDir, { recursive: true, force: true });
      fs.mkdirSync(state.profileDir, { recursive: true, mode: 0o700 });
      const marionettePort = await freePort();
      const prefs = [
        ["browser.shell.checkDefaultBrowser", false],
        ["browser.startup.homepage_override.mstone", "ignore"],
        ["browser.startup.homepage_welcome_url", ""],
        ["browser.aboutwelcome.enabled", false],
        ["datareporting.healthreport.uploadEnabled", false],
        ["app.update.enabled", false],
        ["app.update.auto", false],
        ["toolkit.telemetry.enabled", false],
        ["browser.search.update", false],
        ["browser.sessionstore.resume_from_crash", false],
        ["network.captive-portal-service.enabled", false],
        ["network.connectivity-service.enabled", false],
        ["marionette.port", marionettePort],
      ];
      if (cmd.scale && Math.abs(cmd.scale - 1) > 1e-9) {
        prefs.push(["layout.css.devPixelsPerPx", String(cmd.scale)]);
      }
      const prefText = prefs.map(([name, value]) => `user_pref(${JSON.stringify(name)}, ${JSON.stringify(value)});`).join("\n") + "\n";
      fs.writeFileSync(path.join(state.profileDir, "user.js"), prefText, { mode: 0o600 });
      firefoxArgs = [
        "--profile", state.profileDir,
        "--no-remote",
        "--new-instance",
        "--marionette",
        "--width", "720",
        "--height", "520",
        "--position", "60,50",
        state.fixtureURL,
      ];
      state.child = spawn("/usr/bin/firefox", firefoxArgs, { env: environment, stdio: ["ignore", "pipe", "pipe"] });
      state.child.stdout.on("data", (data) => { state.browserOutput += data.toString(); });
      state.child.stderr.on("data", (data) => { state.browserOutput += data.toString(); });
      try {
        let connected = false;
        await waitForCondition(async () => {
          if (connected) return true;
          try {
            state.marionette = new MarionetteClient(marionettePort);
            await state.marionette.connect();
            connected = true;
            return true;
          } catch {
            if (state.marionette && state.marionette.socket) {
              try { state.marionette.socket.destroy(); } catch {}
            }
            state.marionette = null;
            return false;
          }
        }, 15000, "firefox marionette attempt " + attempt);
        await state.marionette.send("WebDriver:NewSession", { capabilities: { alwaysMatch: { acceptInsecureCerts: false } } });
        lastError = null;
        break;
      } catch (error) {
        lastError = new Error(`${error.message}; browser_output=${state.browserOutput.slice(-2000)}`);
        try { if (state.marionette) state.marionette.close(); } catch {}
        if (state.child) {
          const child = state.child;
          try { child.kill("SIGTERM"); } catch {}
          await new Promise((resolve) => {
            const timer = setTimeout(() => {
              try { child.kill("SIGKILL"); } catch {}
              resolve();
            }, 1500);
            child.once("exit", () => {
              clearTimeout(timer);
              resolve();
            });
          });
        }
        await new Promise((resolve) => setTimeout(resolve, 300));
      }
    }
    if (lastError) {
      throw lastError;
    }
    browserArgs = firefoxArgs;
  } else {
    throw new Error("unsupported browser " + state.browser);
  }

  const evaluate = async (expression, awaitPromise = true) => {
    if (state.browser === "chromium") {
      return await state.cdp.evaluate(expression, awaitPromise);
    }
    if (awaitPromise) {
      return await state.marionette.evaluate(expression);
    }
    return await state.marionette.evaluateAsync(expression);
  };
  await waitForCondition(async () => {
    return await evaluate("Boolean(window.__fixture && document.readyState === 'complete')");
  }, 20000, "fixture page ready");
  await evaluate("window.__fixture.reset()");
  const userAgent = await evaluate("navigator.userAgent");
  const pageURL = await evaluate("window.location.href");
  const environmentState = environmentProbe(cmd);
  return {
    ok: true,
    browser: state.browser,
    userAgent,
    pageURL,
    fixtureURL: state.fixtureURL,
    browserArgs,
    browserPid: state.child.pid,
    systemPid: process.pid,
    managementReachable,
    secretAccessible,
    requests: state.requests.slice(),
    ...environmentState,
  };
}

async function evalInPage(expression, awaitPromise) {
  if (state.browser === "chromium") {
    return await state.cdp.evaluate(expression, true);
  }
  if (awaitPromise) {
    return await state.marionette.evaluate(expression);
  }
  return await state.marionette.evaluateAsync(expression);
}

async function closeBrowser() {
  state.closed = true;
  if (state.browser === "chromium") {
    if (state.cdp) {
      try { await state.cdp.send("Browser.close"); } catch {}
      state.cdp.close();
    }
  } else if (state.browser === "firefox") {
    if (state.marionette) {
      try {
        await Promise.race([
          state.marionette.send("Marionette:Quit", { flags: ["eForceQuit"] }),
          new Promise((resolve) => setTimeout(resolve, 2000)),
        ]);
      } catch {}
      state.marionette.close();
    }
  }
  if (state.child) {
    const child = state.child;
    if (child.exitCode === null) {
      await new Promise((resolve) => {
        const timer = setTimeout(() => {
          try { child.kill("SIGKILL"); } catch {}
          resolve();
        }, 3000);
        child.once("exit", () => {
          clearTimeout(timer);
          resolve();
        });
        try { child.kill("SIGTERM"); } catch { resolve(); }
      });
    }
  }
  if (state.server) {
    await new Promise((resolve) => state.server.close(() => resolve()));
    state.server = null;
  }
}

async function handleCommand(cmd) {
  if (cmd.cmd === "init") {
    writeResponse(await initBrowser(cmd));
    return;
  }
  if (cmd.cmd === "eval") {
    const value = await evalInPage(cmd.expr, true);
    writeResponse({ ok: true, value });
    return;
  }
  if (cmd.cmd === "evalAsync") {
    const value = await evalInPage(cmd.expr, false);
    writeResponse({ ok: true, value });
    return;
  }
  if (cmd.cmd === "separation") {
    const secretAccessible = {};
    for (const secretPath of cmd.secretPaths || []) {
      secretAccessible[secretPath] = fs.existsSync(secretPath);
    }
    const managementReachable = await tcpReachable(cmd.managementPort);
    const environmentState = environmentProbe(cmd);
    writeResponse({ ok: true, secretAccessible, managementReachable, requests: state.requests.slice(), outputTail: state.browserOutput.slice(-2000), ...environmentState });
    return;
  }
  if (cmd.cmd === "close") {
    await closeBrowser();
    writeResponse({ ok: true });
    setTimeout(() => process.exit(0), 20);
    return;
  }
  throw new Error("unknown command " + cmd.cmd);
}

const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
let chain = Promise.resolve();
rl.on("line", (line) => {
  if (!line.trim()) return;
  chain = chain.then(async () => {
    try {
      const cmd = JSON.parse(line);
      await handleCommand(cmd);
    } catch (error) {
      writeResponse({ ok: false, error: String(error && error.stack ? error.stack : error) });
    }
  });
});
rl.on("close", async () => {
  chain = chain.then(async () => {
    if (!state.closed) {
      try { await closeBrowser(); } catch {}
    }
    process.exit(0);
  });
});
process.on("SIGTERM", async () => {
  try { await closeBrowser(); } catch {}
  process.exit(0);
});
process.on("SIGINT", async () => {
  try { await closeBrowser(); } catch {}
  process.exit(0);
});
