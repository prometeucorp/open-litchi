import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import { mkdtemp, rm, truncate, writeFile } from "node:fs/promises";
import http from "node:http";
import type { AddressInfo } from "node:net";
import os from "node:os";
import path from "node:path";
import { after, before, beforeEach, describe, it } from "node:test";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { InMemoryTransport } from "@modelcontextprotocol/sdk/inMemory.js";
import type { Browser } from "playwright";
import {
  BrowserController,
  CHROMIUM_LAUNCH_ARGS,
  DEFAULT_CDP_URL,
  type BrowserBackend,
  type ConsoleLogEntry,
  type NetworkFailureEntry,
  type PageSnapshot,
} from "../src/browser.js";
import {
  LitchiInternalClient,
  LitchiInternalError,
} from "../src/client.js";
import {
  createLitchiMcpServer,
  inferArtifactKind,
  inferMimeType,
  MAX_ARTIFACT_BYTES,
  sanitizeScreenshotName,
} from "../src/index.js";

interface RecordedRequest {
  method: string;
  url: string;
  auth: string | undefined;
  body: unknown;
}

interface MockVmAgentServer {
  baseUrl: string;
  token: string;
  takeoverActive: boolean;
  takeoverChecks: number;
  humanReplyDelayMs: number;
  humanReplyText: string;
  requests: RecordedRequest[];
  reset(): void;
  close(): Promise<void>;
}

async function startMockVmAgent(token: string): Promise<MockVmAgentServer> {
  const state: Omit<MockVmAgentServer, "baseUrl" | "close"> = {
    token,
    takeoverActive: false,
    takeoverChecks: 0,
    humanReplyDelayMs: 0,
    humanReplyText: "Approved — continue.",
    requests: [],
    reset() {
      state.takeoverActive = false;
      state.takeoverChecks = 0;
      state.humanReplyDelayMs = 0;
      state.humanReplyText = "Approved — continue.";
      state.requests.length = 0;
    },
  };

  let artifactCounter = 0;
  let previewCounter = 0;
  let humanReqCounter = 0;

  const server = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (chunk: Buffer) => chunks.push(chunk));
    req.on("end", () => {
      const auth = req.headers.authorization;
      const expectedAuth = `Bearer ${state.token}`;
      if (auth !== expectedAuth) {
        res.writeHead(401, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: "unauthorized" }));
        return;
      }

      const rawBody = Buffer.concat(chunks).toString("utf8");
      const parsedBody = rawBody ? JSON.parse(rawBody) : undefined;
      state.requests.push({
        method: req.method ?? "",
        url: req.url ?? "",
        auth,
        body: parsedBody,
      });

      if (req.method === "POST" && req.url === "/internal/progress") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ ok: true }));
        return;
      }

      if (req.method === "POST" && req.url === "/internal/artifact") {
        artifactCounter += 1;
        const id = `art_${artifactCounter}`;
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(
          JSON.stringify({
            artifact_id: id,
            url: `/api/v1/artifacts/${id}`,
          }),
        );
        return;
      }

      if (req.method === "POST" && req.url === "/internal/preview") {
        previewCounter += 1;
        const id = `prev_${previewCounter}`;
        const port = (parsedBody as { port?: number })?.port ?? 0;
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(
          JSON.stringify({
            preview_id: id,
            path: `/previews/sess_1/${port}/`,
          }),
        );
        return;
      }

      if (req.method === "POST" && req.url === "/internal/human-request") {
        humanReqCounter += 1;
        const id = `hreq_${humanReqCounter}`;
        const respond = () => {
          res.writeHead(200, { "Content-Type": "application/json" });
          res.end(
            JSON.stringify({
              request_id: id,
              reply: state.humanReplyText,
            }),
          );
        };
        if (state.humanReplyDelayMs > 0) {
          setTimeout(respond, state.humanReplyDelayMs);
        } else {
          respond();
        }
        return;
      }

      if (req.method === "GET" && req.url === "/internal/takeover-state") {
        state.takeoverChecks += 1;
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ active: state.takeoverActive }));
        return;
      }

      res.writeHead(404, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "not found" }));
    });
  });

  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const address = server.address() as AddressInfo;

  return {
    get baseUrl() {
      return `http://127.0.0.1:${address.port}`;
    },
    get token() {
      return state.token;
    },
    get takeoverActive() {
      return state.takeoverActive;
    },
    set takeoverActive(val: boolean) {
      state.takeoverActive = val;
    },
    get takeoverChecks() {
      return state.takeoverChecks;
    },
    set takeoverChecks(val: number) {
      state.takeoverChecks = val;
    },
    get humanReplyDelayMs() {
      return state.humanReplyDelayMs;
    },
    set humanReplyDelayMs(val: number) {
      state.humanReplyDelayMs = val;
    },
    get humanReplyText() {
      return state.humanReplyText;
    },
    set humanReplyText(val: string) {
      state.humanReplyText = val;
    },
    get requests() {
      return state.requests;
    },
    reset: state.reset,
    async close() {
      await new Promise<void>((resolve, reject) =>
        server.close((err) => (err ? reject(err) : resolve())),
      );
    },
  };
}

describe("LitchiInternalClient", () => {
  let mockServer: MockVmAgentServer;

  before(async () => {
    mockServer = await startMockVmAgent("secret-vm-token");
  });

  beforeEach(() => {
    mockServer.reset();
  });

  after(async () => {
    await mockServer.close();
  });

  it("sends Bearer auth header and rejects unauthorized requests", async () => {
    const badClient = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: "wrong-token",
    });

    await assert.rejects(
      () => badClient.reportProgress("init", "starting"),
      (err: unknown) => {
        assert.ok(err instanceof LitchiInternalError);
        assert.equal(err.statusCode, 401);
        assert.equal(err.path, "/internal/progress");
        return true;
      },
    );
  });

  it("reports progress to POST /internal/progress", async () => {
    const client = new LitchiInternalClient({
      baseUrl: `${mockServer.baseUrl}/`,
      token: mockServer.token,
    });

    await client.reportProgress("verifying", "Running smoke tests");

    assert.equal(mockServer.requests.length, 1);
    const req = mockServer.requests[0]!;
    assert.equal(req.method, "POST");
    assert.equal(req.url, "/internal/progress");
    assert.equal(req.auth, "Bearer secret-vm-token");
    assert.deepEqual(req.body, {
      phase: "verifying",
      summary: "Running smoke tests",
    });
  });

  it("uploads artifacts as base64 to POST /internal/artifact", async () => {
    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    const pngBytes = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
    const res = await client.uploadArtifact(
      "login-page.png",
      "screenshot",
      "image/png",
      pngBytes,
    );

    assert.match(res.artifact_id, /^art_\d+$/);
    assert.equal(res.url, `/api/v1/artifacts/${res.artifact_id}`);

    const req = mockServer.requests[0]!;
    assert.equal(req.url, "/internal/artifact");
    const body = req.body as Record<string, string>;
    assert.equal(body.name, "login-page.png");
    assert.equal(body.kind, "screenshot");
    assert.equal(body.mime_type, "image/png");
    assert.deepEqual(Buffer.from(body.data_b64!, "base64"), pngBytes);
  });

  it("registers HTTP previews via POST /internal/preview", async () => {
    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    const res = await client.registerPreview("web", 3000);
    assert.match(res.preview_id, /^prev_\d+$/);
    assert.equal(res.path, "/previews/sess_1/3000/");

    const req = mockServer.requests[0]!;
    assert.equal(req.url, "/internal/preview");
    assert.deepEqual(req.body, { name: "web", port: 3000 });
  });

  it("long-polls POST /internal/human-request beyond defaultTimeoutMs", async () => {
    mockServer.humanReplyDelayMs = 120;
    mockServer.humanReplyText = "2FA complete, please continue";

    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
      defaultTimeoutMs: 40, // shorter than delay — proves human-request uses long timeout
      humanRequestTimeoutMs: 5_000,
    });

    const res = await client.requestHumanInput(
      "Please complete 2FA login",
      "Staging SSO requires hardware key",
      true,
    );

    assert.match(res.request_id, /^hreq_\d+$/);
    assert.equal(res.reply, "2FA complete, please continue");

    const req = mockServer.requests[0]!;
    assert.equal(req.url, "/internal/human-request");
    assert.deepEqual(req.body, {
      question: "Please complete 2FA login",
      reason: "Staging SSO requires hardware key",
      needs_browser_takeover: true,
    });
  });

  it("reads takeover state from GET /internal/takeover-state", async () => {
    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    mockServer.takeoverActive = false;
    assert.equal(await client.isTakeoverActive(), false);

    mockServer.takeoverActive = true;
    assert.equal(await client.isTakeoverActive(), true);
  });
});

describe("BrowserController takeover blocking and ring buffers", () => {
  let mockServer: MockVmAgentServer;

  before(async () => {
    mockServer = await startMockVmAgent("takeover-token");
  });

  beforeEach(() => {
    mockServer.reset();
  });

  after(async () => {
    await mockServer.close();
  });

  it("blocks in waitWhileTakeoverActive while active=true and unblocks immediately when flipped to false", async () => {
    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    const controller = new BrowserController({
      client,
      takeoverPollIntervalMs: 25,
    });

    mockServer.takeoverActive = true;
    let resolved = false;
    const waitPromise = controller.waitWhileTakeoverActive().then(() => {
      resolved = true;
    });

    // Give it several poll intervals while active=true
    await new Promise((r) => setTimeout(r, 90));
    assert.equal(resolved, false, "must stay blocked while takeover is active");
    assert.ok(
      mockServer.takeoverChecks >= 2,
      `expected multiple takeover polls, got ${mockServer.takeoverChecks}`,
    );

    // Flip takeover off -> should resolve promptly on next poll
    const flippedAt = Date.now();
    mockServer.takeoverActive = false;
    await waitPromise;
    const elapsedMs = Date.now() - flippedAt;

    assert.equal(resolved, true);
    assert.ok(
      elapsedMs < 200,
      `expected prompt unblock after takeover ended, took ${elapsedMs}ms`,
    );
  });

  it("lazily launches browser once, persists page, enforces takeover on mutations, and caps ring buffers at 100", async () => {
    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    let launchCount = 0;
    const pageEmitter = new EventEmitter();
    const contextEmitter = new EventEmitter();
    const browserEmitter = new EventEmitter();
    let currentUrl = "about:blank";
    const clickedSelectors: string[] = [];

    const fakePage = Object.assign(pageEmitter, {
      isClosed: () => false,
      url: () => currentUrl,
      title: async () => `Title for ${currentUrl}`,
      goto: async (url: string) => {
        currentUrl = url;
        return { status: () => 200 };
      },
      locator: (selector: string) => ({
        first: () => ({
          click: async () => {
            clickedSelectors.push(selector);
          },
          fill: async () => {},
          pressSequentially: async () => {},
          press: async () => {},
        }),
      }),
      keyboard: {
        press: async () => {},
      },
      waitForLoadState: async () => {},
      screenshot: async () => Buffer.from("fake-png"),
      evaluate: async () => ({
        url: currentUrl,
        title: "Fake",
        text: "Hello",
        interactiveElements: [],
      }),
    });

    const fakeContext = Object.assign(contextEmitter, {
      pages: () => [fakePage],
      newPage: async () => fakePage,
      close: async () => {},
    });

    const fakeBrowser = Object.assign(browserEmitter, {
      isConnected: () => true,
      newContext: async () => fakeContext,
      close: async () => {},
    });

    const controller = new BrowserController({
      client,
      takeoverPollIntervalMs: 20,
      maxLogEntries: 100,
      browserLauncher: async () => {
        launchCount += 1;
        return fakeBrowser as unknown as Browser;
      },
    });

    // Reading logs before any browser action does not launch Chromium
    assert.deepEqual(controller.getConsoleLogs(), []);
    assert.deepEqual(controller.getNetworkLogs(), []);
    assert.equal(launchCount, 0);

    // Mutating action blocks while takeover is active
    mockServer.takeoverActive = true;
    const navPromise = controller.navigate("http://localhost:3000/app");
    await new Promise((r) => setTimeout(r, 60));
    assert.equal(
      launchCount,
      0,
      "must not launch/navigate while takeover is active",
    );

    mockServer.takeoverActive = false;
    const navResult = await navPromise;
    assert.equal(launchCount, 1);
    assert.equal(navResult.url, "http://localhost:3000/app");
    assert.equal(navResult.status, 200);

    // Subsequent action reuses persistent browser/page (no second launch)
    await controller.click("#submit-btn");
    assert.equal(launchCount, 1);
    assert.deepEqual(clickedSelectors, ["#submit-btn"]);

    // Verify console ring buffer caps at 100 entries
    for (let i = 1; i <= 115; i += 1) {
      pageEmitter.emit("console", {
        type: () => (i % 2 === 0 ? "error" : "log"),
        text: () => `msg-${i}`,
      });
    }
    const allConsole = controller.getConsoleLogs();
    assert.equal(allConsole.length, 100);
    assert.equal(allConsole[0]?.text, "msg-16");
    assert.equal(allConsole[99]?.text, "msg-115");
    assert.equal(controller.getConsoleLogs(3).length, 3);
    assert.equal(controller.getConsoleLogs(3)[0]?.text, "msg-113");

    // Verify network ring buffer ignores <400 and caps >=400 + requestfailed at 100
    pageEmitter.emit("response", {
      status: () => 200,
      statusText: () => "OK",
      url: () => "http://localhost:3000/ok",
      request: () => ({ method: () => "GET" }),
    });
    for (let i = 1; i <= 105; i += 1) {
      pageEmitter.emit("response", {
        status: () => 500,
        statusText: () => "Internal Server Error",
        url: () => `http://localhost:3000/fail-${i}`,
        request: () => ({ method: () => "POST" }),
      });
    }
    pageEmitter.emit("requestfailed", {
      url: () => "http://localhost:3000/down",
      method: () => "GET",
      failure: () => ({ errorText: "net::ERR_CONNECTION_REFUSED" }),
    });

    const allNet = controller.getNetworkLogs();
    assert.equal(allNet.length, 100);
    assert.equal(allNet[0]?.url, "http://localhost:3000/fail-7");
    assert.equal(allNet[99]?.url, "http://localhost:3000/down");
    assert.equal(allNet[99]?.status, null);
    assert.equal(allNet[99]?.failure, "net::ERR_CONNECTION_REFUSED");

    await controller.close();
  });

  it("exposes expected Xvfb/noVNC Chromium launch flags", () => {
    assert.ok(CHROMIUM_LAUNCH_ARGS.includes("--no-sandbox"));
    assert.ok(CHROMIUM_LAUNCH_ARGS.includes("--disable-dev-shm-usage"));
    assert.ok(CHROMIUM_LAUNCH_ARGS.includes("--window-size=1280,800"));
    assert.ok(CHROMIUM_LAUNCH_ARGS.includes("--window-position=0,0"));
  });
});

describe("BrowserController persistent CDP attachment", () => {
  let mockServer: MockVmAgentServer;

  before(async () => {
    mockServer = await startMockVmAgent("cdp-token");
  });

  beforeEach(() => {
    mockServer.reset();
  });

  after(async () => {
    await mockServer.close();
  });

  function makeFakePage(opts: {
    url: string;
    visible?: boolean;
    closed?: boolean;
  }) {
    const emitter = new EventEmitter();
    let currentUrl = opts.url;
    let isVisible = Boolean(opts.visible);
    let closed = Boolean(opts.closed);
    let bringToFrontCount = 0;
    let closeCount = 0;

    const page = Object.assign(emitter, {
      isClosed: () => closed,
      url: () => currentUrl,
      title: async () => `Title for ${currentUrl}`,
      bringToFront: async () => {
        bringToFrontCount += 1;
      },
      close: async () => {
        closeCount += 1;
        closed = true;
      },
      goto: async (url: string) => {
        currentUrl = url;
        return { status: () => 200 };
      },
      locator: () => ({
        first: () => ({
          click: async () => {},
          fill: async () => {},
          pressSequentially: async () => {},
          press: async () => {},
        }),
      }),
      keyboard: {
        press: async () => {},
      },
      waitForLoadState: async () => {},
      screenshot: async () => Buffer.from("fake-png"),
      evaluate: async (fn: unknown) => {
        // Distinguish visibility probe from snapshot() evaluation.
        if (typeof fn === "function" && fn.toString().includes("visibilityState")) {
          return isVisible;
        }
        return {
          url: currentUrl,
          title: `Title for ${currentUrl}`,
          text: `Body of ${currentUrl}`,
          interactiveElements: [],
        };
      },
      getBringToFrontCount: () => bringToFrontCount,
      getCloseCount: () => closeCount,
      setVisible(v: boolean) {
        isVisible = v;
      },
    });
    return page;
  }

  it("reuses existing default context and visible non-devtools page over CDP, attaches listeners to all pages, and disconnects without closing context", async () => {
    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    const devtoolsPage = makeFakePage({
      url: "devtools://devtools/bundled/inspector.html",
      visible: true,
    });
    const backgroundTab = makeFakePage({
      url: "http://127.0.0.1:3000/home",
      visible: false,
    });
    const visibleTab = makeFakePage({
      url: "http://127.0.0.1:3000/dashboard",
      visible: true,
    });
    const blankTab = makeFakePage({
      url: "about:blank",
      visible: false,
    });

    const contextEmitter = new EventEmitter();
    const browserEmitter = new EventEmitter();
    let newContextCalls = 0;
    let contextCloseCalls = 0;
    let browserCloseCalls = 0;
    let newPageCalls = 0;
    const connectedUrls: string[] = [];

    const existingContext = Object.assign(contextEmitter, {
      pages: () => [devtoolsPage, backgroundTab, visibleTab, blankTab],
      newPage: async () => {
        newPageCalls += 1;
        return blankTab;
      },
      close: async () => {
        contextCloseCalls += 1;
      },
    });

    const fakeBrowser = Object.assign(browserEmitter, {
      isConnected: () => true,
      contexts: () => [existingContext],
      newContext: async () => {
        newContextCalls += 1;
        return existingContext;
      },
      close: async () => {
        browserCloseCalls += 1;
      },
    });

    const controller = new BrowserController({
      client,
      cdpUrl: DEFAULT_CDP_URL,
      cdpConnector: async (url) => {
        connectedUrls.push(url);
        return fakeBrowser as unknown as Browser;
      },
    });

    // Snapshot should pick the visible non-devtools tab without creating a new context/page.
    const snap = await controller.snapshot();
    assert.deepEqual(connectedUrls, [DEFAULT_CDP_URL]);
    assert.equal(controller.isAttachedOverCDP(), true);
    assert.equal(newContextCalls, 0, "must reuse existing default context");
    assert.equal(newPageCalls, 0, "must reuse existing visible page");
    assert.equal(snap.url, "http://127.0.0.1:3000/dashboard");

    // Listeners must be attached to ALL existing open pages (including backgroundTab).
    backgroundTab.emit("console", {
      type: () => "warn",
      text: () => "from-background-tab",
    });
    visibleTab.emit("console", {
      type: () => "error",
      text: () => "from-visible-tab",
    });
    const logs = controller.getConsoleLogs();
    assert.deepEqual(
      logs.map((l) => l.text),
      ["from-background-tab", "from-visible-tab"],
    );

    // Navigating brings the active tab to front and reuses the same tab.
    const navRes = await controller.navigate("http://127.0.0.1:3000/settings");
    assert.equal(navRes.url, "http://127.0.0.1:3000/settings");
    assert.equal(visibleTab.getBringToFrontCount(), 1);

    // If the operator switches to another tab, subsequent calls follow the newly visible tab.
    visibleTab.setVisible(false);
    backgroundTab.setVisible(true);
    const snapAfterSwitch = await controller.snapshot();
    assert.equal(snapAfterSwitch.url, "http://127.0.0.1:3000/home");

    // CRITICAL: close() must disconnect browser ONLY and NEVER close context or tabs.
    await controller.close();
    assert.equal(controller.isAttachedOverCDP(), false);
    assert.equal(contextCloseCalls, 0, "must NOT call context.close() when attached over CDP");
    assert.equal(visibleTab.getCloseCount(), 0, "must NOT close tabs when attached over CDP");
    assert.equal(backgroundTab.getCloseCount(), 0, "must NOT close background tabs when attached over CDP");
    assert.equal(browserCloseCalls, 1, "must call browser.close() to disconnect CDP client");
  });

  it("picks last open non-blank page when no tab reports visible over CDP", async () => {
    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    const firstAppTab = makeFakePage({
      url: "http://127.0.0.1:3000/first",
      visible: false,
    });
    const secondAppTab = makeFakePage({
      url: "http://127.0.0.1:3000/second",
      visible: false,
    });
    const trailingBlank = makeFakePage({
      url: "about:blank",
      visible: false,
    });

    const existingContext = Object.assign(new EventEmitter(), {
      pages: () => [firstAppTab, secondAppTab, trailingBlank],
      newPage: async () => trailingBlank,
      close: async () => {},
    });
    const fakeBrowser = Object.assign(new EventEmitter(), {
      isConnected: () => true,
      contexts: () => [existingContext],
      newContext: async () => existingContext,
      close: async () => {},
    });

    const controller = new BrowserController({
      client,
      cdpConnector: async () => fakeBrowser as unknown as Browser,
    });

    const snap = await controller.snapshot();
    assert.equal(snap.url, "http://127.0.0.1:3000/second");
    await controller.close();
  });

  it("falls back to launching browser cleanly when CDP endpoint is unreachable", async () => {
    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    let cdpAttempts = 0;
    let launchAttempts = 0;
    let contextCloseCalls = 0;
    let browserCloseCalls = 0;

    const launchedPage = makeFakePage({ url: "about:blank", visible: true });
    const launchedContext = Object.assign(new EventEmitter(), {
      pages: () => [launchedPage],
      newPage: async () => launchedPage,
      close: async () => {
        contextCloseCalls += 1;
      },
    });
    const launchedBrowser = Object.assign(new EventEmitter(), {
      isConnected: () => true,
      contexts: () => [],
      newContext: async () => launchedContext,
      close: async () => {
        browserCloseCalls += 1;
      },
    });

    const controller = new BrowserController({
      client,
      cdpUrl: "http://127.0.0.1:19222",
      cdpConnector: async () => {
        cdpAttempts += 1;
        throw new Error("connect ECONNREFUSED 127.0.0.1:19222");
      },
      browserLauncher: async () => {
        launchAttempts += 1;
        return launchedBrowser as unknown as Browser;
      },
    });

    const nav = await controller.navigate("http://127.0.0.1:3000/fallback");
    assert.equal(cdpAttempts, 1);
    assert.equal(launchAttempts, 1);
    assert.equal(controller.isAttachedOverCDP(), false);
    assert.equal(nav.url, "http://127.0.0.1:3000/fallback");

    // Non-CDP fallback must still close both context and browser on close().
    await controller.close();
    assert.equal(contextCloseCalls, 1);
    assert.equal(browserCloseCalls, 1);
  });

  it("disables CDP when LITCHI_BROWSER_CDP_URL is off/false/none or headless is true", async () => {
    const client = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    const prevEnv = process.env.LITCHI_BROWSER_CDP_URL;
    try {
      for (const disabledVal of ["off", "false", "none"]) {
        process.env.LITCHI_BROWSER_CDP_URL = disabledVal;
        let cdpCalled = false;
        let launchCalled = false;

        const page = makeFakePage({ url: "about:blank", visible: true });
        const ctx = Object.assign(new EventEmitter(), {
          pages: () => [page],
          newPage: async () => page,
          close: async () => {},
        });
        const br = Object.assign(new EventEmitter(), {
          isConnected: () => true,
          contexts: () => [],
          newContext: async () => ctx,
          close: async () => {},
        });

        const controller = new BrowserController({
          client,
          cdpConnector: async () => {
            cdpCalled = true;
            return br as unknown as Browser;
          },
          browserLauncher: async () => {
            launchCalled = true;
            return br as unknown as Browser;
          },
        });

        await controller.snapshot();
        assert.equal(cdpCalled, false, `CDP must be disabled for "${disabledVal}"`);
        assert.equal(launchCalled, true);
        await controller.close();
      }

      // headless: true must also bypass CDP even when cdpUrl is provided.
      delete process.env.LITCHI_BROWSER_CDP_URL;
      let cdpCalledHeadless = false;
      let launchCalledHeadless = false;
      const page = makeFakePage({ url: "about:blank", visible: true });
      const ctx = Object.assign(new EventEmitter(), {
        pages: () => [page],
        newPage: async () => page,
        close: async () => {},
      });
      const br = Object.assign(new EventEmitter(), {
        isConnected: () => true,
        contexts: () => [],
        newContext: async () => ctx,
        close: async () => {},
      });
      const headlessCtrl = new BrowserController({
        client,
        headless: true,
        cdpUrl: DEFAULT_CDP_URL,
        cdpConnector: async () => {
          cdpCalledHeadless = true;
          return br as unknown as Browser;
        },
        browserLauncher: async () => {
          launchCalledHeadless = true;
          return br as unknown as Browser;
        },
      });
      await headlessCtrl.snapshot();
      assert.equal(cdpCalledHeadless, false);
      assert.equal(launchCalledHeadless, true);
      await headlessCtrl.close();
    } finally {
      if (prevEnv === undefined) {
        delete process.env.LITCHI_BROWSER_CDP_URL;
      } else {
        process.env.LITCHI_BROWSER_CDP_URL = prevEnv;
      }
    }
  });
});

describe("MCP Server tool registration and handler wiring", () => {
  let mockServer: MockVmAgentServer;
  let mcpClient: Client;
  let mcpServer: ReturnType<typeof createLitchiMcpServer>;
  let browserCalls: Array<{ method: string; args: unknown[] }>;
  let shouldFailNavigate = false;

  before(async () => {
    mockServer = await startMockVmAgent("mcp-wire-token");
    browserCalls = [];

    const internalClient = new LitchiInternalClient({
      baseUrl: mockServer.baseUrl,
      token: mockServer.token,
    });

    const fakeSnapshot: PageSnapshot = {
      url: "http://localhost:3000/tasks",
      title: "Smoke Tasks",
      text: "Tasks (1)\nBuy milk",
      interactiveElements: [
        {
          tag: "input",
          role: null,
          text: "",
          id: "task-input",
          name: "title",
          href: null,
          placeholder: "New task...",
          selector: "#task-input",
        },
        {
          tag: "button",
          role: "button",
          text: "Add Task",
          id: "add-btn",
          name: null,
          href: null,
          placeholder: null,
          selector: "#add-btn",
        },
      ],
    };

    const consoleEntries: ConsoleLogEntry[] = [
      {
        type: "error",
        text: "Uncaught ReferenceError: foo is not defined",
        timestamp: "2026-12-08T22:00:00.000Z",
      },
    ];

    const networkEntries: NetworkFailureEntry[] = [
      {
        url: "http://localhost:3000/api/missing",
        method: "GET",
        status: 404,
        failure: "Not Found",
        timestamp: "2026-12-08T22:00:01.000Z",
      },
    ];

    const fakeBrowser: BrowserBackend = {
      async waitWhileTakeoverActive() {
        browserCalls.push({ method: "waitWhileTakeoverActive", args: [] });
      },
      async navigate(url) {
        browserCalls.push({ method: "navigate", args: [url] });
        if (shouldFailNavigate) {
          throw new Error("net::ERR_CONNECTION_REFUSED");
        }
        return { url, title: "Smoke Tasks", status: 200 };
      },
      async snapshot() {
        browserCalls.push({ method: "snapshot", args: [] });
        return fakeSnapshot;
      },
      async click(selector) {
        browserCalls.push({ method: "click", args: [selector] });
        return { url: "http://localhost:3000/tasks", title: "Smoke Tasks" };
      },
      async type(selector, text, options) {
        browserCalls.push({ method: "type", args: [selector, text, options] });
        return { url: "http://localhost:3000/tasks", title: "Smoke Tasks" };
      },
      async press(key) {
        browserCalls.push({ method: "press", args: [key] });
        return { url: "http://localhost:3000/tasks", title: "Smoke Tasks" };
      },
      async screenshot(options) {
        browserCalls.push({ method: "screenshot", args: [options] });
        return {
          buffer: Buffer.from([0x89, 0x50, 0x4e, 0x47, 1, 2, 3, 4]),
          url: "http://localhost:3000/tasks",
          title: "Smoke Tasks",
        };
      },
      getConsoleLogs(limit) {
        browserCalls.push({ method: "getConsoleLogs", args: [limit] });
        return limit ? consoleEntries.slice(-limit) : consoleEntries;
      },
      getNetworkLogs(limit) {
        browserCalls.push({ method: "getNetworkLogs", args: [limit] });
        return limit ? networkEntries.slice(-limit) : networkEntries;
      },
      async close() {
        browserCalls.push({ method: "close", args: [] });
      },
    };

    mcpServer = createLitchiMcpServer({
      client: internalClient,
      browser: fakeBrowser,
    });

    const [clientTransport, serverTransport] =
      InMemoryTransport.createLinkedPair();
    mcpClient = new Client(
      { name: "litchi-mcp-test-client", version: "0.1.0" },
      { capabilities: {} },
    );

    await Promise.all([
      mcpServer.connect(serverTransport),
      mcpClient.connect(clientTransport),
    ]);
  });

  beforeEach(() => {
    mockServer.reset();
    browserCalls.length = 0;
    shouldFailNavigate = false;
  });

  after(async () => {
    await mcpClient.close();
    await mcpServer.close();
    await mockServer.close();
  });

  it("registers all 12 required MCP tools", async () => {
    const { tools } = await mcpClient.listTools();
    const names = tools.map((t) => t.name).sort();

    assert.deepEqual(names, [
      "browser_click",
      "browser_console_logs",
      "browser_navigate",
      "browser_network_logs",
      "browser_press",
      "browser_screenshot",
      "browser_snapshot",
      "browser_type",
      "litchi_register_preview",
      "litchi_report_progress",
      "litchi_request_human_input",
      "litchi_save_artifact",
    ]);
  });

  it("wires all browser tools cleanly to BrowserBackend", async () => {
    const getText = (result: Awaited<ReturnType<Client["callTool"]>>) => {
      assert.ok(!result.isError, `unexpected tool error: ${JSON.stringify(result)}`);
      const content = result.content as Array<{ type: string; text?: string }>;
      return content[0]?.text ?? "";
    };

    const navText = getText(
      await mcpClient.callTool({
        name: "browser_navigate",
        arguments: { url: "http://localhost:3000/tasks" },
      }),
    );
    assert.equal(JSON.parse(navText).status, 200);

    const snapText = getText(
      await mcpClient.callTool({
        name: "browser_snapshot",
        arguments: {},
      }),
    );
    assert.match(snapText, /URL: http:\/\/localhost:3000\/tasks/);
    assert.match(snapText, /#task-input/);
    assert.match(snapText, /Add Task/);

    const typeText = getText(
      await mcpClient.callTool({
        name: "browser_type",
        arguments: {
          selector: "#task-input",
          text: "Ship M1",
          clear: true,
          submit: true,
        },
      }),
    );
    assert.equal(JSON.parse(typeText).submitted, true);
    assert.deepEqual(browserCalls.find((c) => c.method === "type")?.args, [
      "#task-input",
      "Ship M1",
      { clear: true, submit: true },
    ]);

    const clickText = getText(
      await mcpClient.callTool({
        name: "browser_click",
        arguments: { selector: "#add-btn" },
      }),
    );
    assert.equal(JSON.parse(clickText).clicked, "#add-btn");

    const pressText = getText(
      await mcpClient.callTool({
        name: "browser_press",
        arguments: { key: "Escape" },
      }),
    );
    assert.equal(JSON.parse(pressText).pressed, "Escape");

    const consoleText = getText(
      await mcpClient.callTool({
        name: "browser_console_logs",
        arguments: { limit: 10 },
      }),
    );
    assert.equal(JSON.parse(consoleText).count, 1);

    const netText = getText(
      await mcpClient.callTool({
        name: "browser_network_logs",
        arguments: { limit: 5 },
      }),
    );
    assert.equal(JSON.parse(netText).entries[0].status, 404);
  });

  it("uploads PNG screenshot artifact via litchi-vm-agent in browser_screenshot", async () => {
    const result = await mcpClient.callTool({
      name: "browser_screenshot",
      arguments: { label: "Login 2FA!", full_page: true },
    });

    assert.ok(!result.isError);
    const content = result.content as Array<{ type: string; text?: string }>;
    const parsed = JSON.parse(content[0]!.text!);

    assert.match(parsed.artifact_id, /^art_\d+$/);
    assert.equal(parsed.url, `/api/v1/artifacts/${parsed.artifact_id}`);
    assert.equal(parsed.name, "login-2fa.png");
    assert.equal(parsed.full_page, true);
    assert.equal(parsed.bytes, 8);

    const artifactReq = mockServer.requests.find(
      (r) => r.url === "/internal/artifact",
    );
    assert.ok(artifactReq);
    assert.equal(
      (artifactReq.body as Record<string, string>).kind,
      "screenshot",
    );
    assert.equal(
      (artifactReq.body as Record<string, string>).mime_type,
      "image/png",
    );
  });

  it("wires orchestration tools to litchi-vm-agent internal HTTP endpoints", async () => {
    const prog = await mcpClient.callTool({
      name: "litchi_report_progress",
      arguments: { phase: "implementing", summary: "Added MCP server" },
    });
    assert.ok(!prog.isError);

    const prev = await mcpClient.callTool({
      name: "litchi_register_preview",
      arguments: { name: "web", port: 3000 },
    });
    assert.ok(!prev.isError);
    const prevJson = JSON.parse(
      (prev.content as Array<{ text?: string }>)[0]!.text!,
    );
    assert.equal(prevJson.path, "/previews/sess_1/3000/");

    mockServer.humanReplyText = "Go with option A";
    const human = await mcpClient.callTool({
      name: "litchi_request_human_input",
      arguments: {
        question: "Option A or B?",
        reason: "Architecture tradeoff",
        needs_browser_takeover: false,
      },
    });
    assert.ok(!human.isError);
    const humanJson = JSON.parse(
      (human.content as Array<{ text?: string }>)[0]!.text!,
    );
    assert.equal(humanJson.reply, "Go with option A");

    assert.deepEqual(
      mockServer.requests.map((r) => r.url),
      ["/internal/progress", "/internal/preview", "/internal/human-request"],
    );
  });

  it("returns isError=true when a browser action throws instead of crashing", async () => {
    shouldFailNavigate = true;
    const result = await mcpClient.callTool({
      name: "browser_navigate",
      arguments: { url: "http://127.0.0.1:9999" },
    });

    assert.equal(result.isError, true);
    const text = (result.content as Array<{ text?: string }>)[0]?.text ?? "";
    assert.match(text, /ERR_CONNECTION_REFUSED/);
  });

  it("sanitizes screenshot artifact filenames safely", () => {
    assert.equal(sanitizeScreenshotName("Home / Dashboard.png"), "home-dashboard.png");
    assert.equal(sanitizeScreenshotName("  Login #1  "), "login-1.png");
    assert.match(sanitizeScreenshotName(undefined), /^screenshot-.*\.png$/);
    assert.match(sanitizeScreenshotName("///"), /^screenshot-.*\.png$/);
  });

  it("uploads valid local files via litchi_save_artifact with MIME and kind inference", async () => {
    const tmpDir = await mkdtemp(path.join(os.tmpdir(), "litchi-mcp-art-"));
    try {
      const reportPath = path.join(tmpDir, "junit.json");
      const reportBytes = Buffer.from(JSON.stringify({ passed: 12, failed: 0 }), "utf8");
      await writeFile(reportPath, reportBytes);

      const res = await mcpClient.callTool({
        name: "litchi_save_artifact",
        arguments: {
          name: "junit-report.json",
          path: reportPath,
          kind: "report",
        },
      });
      assert.ok(!res.isError, `unexpected error: ${JSON.stringify(res)}`);
      const parsed = JSON.parse((res.content as Array<{ text?: string }>)[0]!.text!);
      assert.match(parsed.artifact_id, /^art_\d+$/);
      assert.equal(parsed.url, `/api/v1/artifacts/${parsed.artifact_id}`);
      assert.equal(parsed.name, "junit-report.json");
      assert.equal(parsed.kind, "report");
      assert.equal(parsed.mime_type, "application/json");
      assert.equal(parsed.bytes, reportBytes.byteLength);

      const uploadedReq = mockServer.requests.find(
        (r) => r.url === "/internal/artifact",
      );
      assert.ok(uploadedReq);
      const reqBody = uploadedReq.body as Record<string, string>;
      assert.equal(reqBody.name, "junit-report.json");
      assert.equal(reqBody.kind, "report");
      assert.equal(reqBody.mime_type, "application/json");
      assert.deepEqual(Buffer.from(reqBody.data_b64!, "base64"), reportBytes);

      // Omitted kind infers "log" + "text/plain" for .log file
      const logPath = path.join(tmpDir, "server.log");
      await writeFile(logPath, "line 1\nline 2\n", "utf8");
      const logRes = await mcpClient.callTool({
        name: "litchi_save_artifact",
        arguments: {
          name: "server.log",
          path: logPath,
        },
      });
      assert.ok(!logRes.isError);
      const logParsed = JSON.parse(
        (logRes.content as Array<{ text?: string }>)[0]!.text!,
      );
      assert.equal(logParsed.kind, "log");
      assert.equal(logParsed.mime_type, "text/plain");
    } finally {
      await rm(tmpDir, { recursive: true, force: true });
    }
  });

  it("rejects files exceeding 10 MiB in litchi_save_artifact without uploading", async () => {
    const tmpDir = await mkdtemp(path.join(os.tmpdir(), "litchi-mcp-big-"));
    try {
      const bigPath = path.join(tmpDir, "huge.bin");
      await writeFile(bigPath, Buffer.alloc(0));
      await truncate(bigPath, MAX_ARTIFACT_BYTES + 1);

      const res = await mcpClient.callTool({
        name: "litchi_save_artifact",
        arguments: {
          name: "huge.bin",
          path: bigPath,
          kind: "log",
        },
      });

      assert.equal(res.isError, true);
      const text = (res.content as Array<{ text?: string }>)[0]?.text ?? "";
      assert.match(text, /exceeds maximum allowed size/i);
      assert.equal(
        mockServer.requests.filter((r) => r.url === "/internal/artifact").length,
        0,
        "must not upload oversized files",
      );
    } finally {
      await rm(tmpDir, { recursive: true, force: true });
    }
  });

  it("returns error for missing file or directory in litchi_save_artifact", async () => {
    const tmpDir = await mkdtemp(path.join(os.tmpdir(), "litchi-mcp-miss-"));
    try {
      const missingPath = path.join(tmpDir, "does-not-exist.txt");
      const missingRes = await mcpClient.callTool({
        name: "litchi_save_artifact",
        arguments: {
          name: "missing.txt",
          path: missingPath,
        },
      });
      assert.equal(missingRes.isError, true);
      const missingText =
        (missingRes.content as Array<{ text?: string }>)[0]?.text ?? "";
      assert.match(missingText, /ENOENT|no such file/i);

      const dirRes = await mcpClient.callTool({
        name: "litchi_save_artifact",
        arguments: {
          name: "dir.txt",
          path: tmpDir,
        },
      });
      assert.equal(dirRes.isError, true);
      const dirText = (dirRes.content as Array<{ text?: string }>)[0]?.text ?? "";
      assert.match(dirText, /not a regular file/i);

      assert.equal(
        mockServer.requests.filter((r) => r.url === "/internal/artifact").length,
        0,
      );
    } finally {
      await rm(tmpDir, { recursive: true, force: true });
    }
  });

  it("infers MIME types and artifact kinds from extensions", () => {
    assert.equal(inferMimeType("/tmp/a.png"), "image/png");
    assert.equal(inferMimeType("/tmp/clip.webm"), "video/webm");
    assert.equal(inferMimeType("/tmp/report.HTML"), "text/html");
    assert.equal(inferMimeType("/tmp/noext", "trace.json"), "application/json");
    assert.equal(inferMimeType("/tmp/unknown.xyz"), "application/octet-stream");

    assert.equal(inferArtifactKind("image/png", "/tmp/a.png"), "screenshot");
    assert.equal(inferArtifactKind("video/mp4", "/tmp/a.mp4"), "video");
    assert.equal(inferArtifactKind("text/plain", "/tmp/app.log"), "log");
    assert.equal(inferArtifactKind("text/html", "/tmp/report.html"), "report");
  });
});
