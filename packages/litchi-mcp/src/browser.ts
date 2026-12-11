import {
  chromium,
  type Browser,
  type BrowserContext,
  type ConsoleMessage,
  type Page,
  type Request,
  type Response,
} from "playwright";

export interface TakeoverClient {
  isTakeoverActive(): Promise<boolean>;
}

export interface ConsoleLogEntry {
  type: string;
  text: string;
  timestamp: string;
}

export interface NetworkFailureEntry {
  url: string;
  method: string;
  status: number | null;
  failure: string | null;
  timestamp: string;
}

export interface InteractiveElement {
  tag: string;
  role: string | null;
  text: string;
  id: string | null;
  name: string | null;
  href: string | null;
  placeholder: string | null;
  selector: string;
}

export interface PageSnapshot {
  url: string;
  title: string;
  text: string;
  interactiveElements: InteractiveElement[];
}

export interface NavigateResult {
  url: string;
  title: string;
  status: number | null;
}

export interface PageActionResult {
  url: string;
  title: string;
}

export interface ScreenshotResult {
  buffer: Buffer;
  url: string;
  title: string;
}

export interface TypeOptions {
  clear?: boolean;
  submit?: boolean;
}

export interface ScreenshotOptions {
  fullPage?: boolean;
}

export interface BrowserBackend {
  waitWhileTakeoverActive(signal?: AbortSignal): Promise<void>;
  navigate(url: string): Promise<NavigateResult>;
  snapshot(): Promise<PageSnapshot>;
  click(selector: string): Promise<PageActionResult>;
  type(
    selector: string,
    text: string,
    options?: TypeOptions,
  ): Promise<PageActionResult>;
  press(key: string): Promise<PageActionResult>;
  screenshot(options?: ScreenshotOptions): Promise<ScreenshotResult>;
  getConsoleLogs(limit?: number): ConsoleLogEntry[];
  getNetworkLogs(limit?: number): NetworkFailureEntry[];
  close(): Promise<void>;
}

export interface BrowserControllerOptions {
  client: TakeoverClient;
  headless?: boolean;
  viewport?: { width: number; height: number };
  takeoverPollIntervalMs?: number;
  maxLogEntries?: number;
  actionTimeoutMs?: number;
  cdpUrl?: string;
  cdpConnector?: (url: string) => Promise<Browser>;
  browserLauncher?: () => Promise<Browser>;
}

export const DEFAULT_CDP_URL = "http://127.0.0.1:9222";

export const CHROMIUM_LAUNCH_ARGS = [
  "--no-sandbox",
  "--disable-dev-shm-usage",
  "--window-size=1280,800",
  "--window-position=0,0",
] as const;

const DEFAULT_VIEWPORT = { width: 1280, height: 800 } as const;
const DEFAULT_TAKEOVER_POLL_MS = 500;
const DEFAULT_MAX_LOG_ENTRIES = 100;
const DEFAULT_ACTION_TIMEOUT_MS = 30_000;
const DEFAULT_CDP_CONNECT_TIMEOUT_MS = 5_000;
const PAGE_VISIBILITY_CHECK_TIMEOUT_MS = 500;
const MAX_SNAPSHOT_TEXT_CHARS = 4_000;
const MAX_INTERACTIVE_ELEMENTS = 100;

function isDisabledCdpValue(value: string): boolean {
  const lower = value.trim().toLowerCase();
  return lower === "off" || lower === "false" || lower === "none";
}

function resolveCdpUrl(
  options: BrowserControllerOptions,
  headless: boolean,
): string | null {
  if (headless) {
    return null;
  }
  if (options.cdpUrl !== undefined) {
    const trimmed = options.cdpUrl.trim();
    if (trimmed === "" || isDisabledCdpValue(trimmed)) {
      return null;
    }
    return trimmed;
  }
  if (options.browserLauncher && !options.cdpConnector) {
    return null;
  }
  const envVal = process.env.LITCHI_BROWSER_CDP_URL;
  if (envVal === undefined || envVal.trim() === "") {
    return DEFAULT_CDP_URL;
  }
  if (isDisabledCdpValue(envVal)) {
    return null;
  }
  return envVal.trim();
}

function isBlankPageUrl(url: string): boolean {
  const lower = url.trim().toLowerCase();
  return (
    lower === "" ||
    lower === "about:blank" ||
    lower.startsWith("chrome://newtab")
  );
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  if (signal?.aborted) {
    return Promise.reject(
      signal.reason instanceof Error
        ? signal.reason
        : new Error("Operation aborted"),
    );
  }

  return new Promise<void>((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(timer);
      reject(
        signal?.reason instanceof Error
          ? signal.reason
          : new Error("Operation aborted"),
      );
    };

    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);

    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

function pushRing<T>(buffer: T[], item: T, maxEntries: number): void {
  buffer.push(item);
  if (buffer.length > maxEntries) {
    buffer.splice(0, buffer.length - maxEntries);
  }
}

export class BrowserController implements BrowserBackend {
  private readonly client: TakeoverClient;
  private readonly headless: boolean;
  private readonly viewport: { width: number; height: number };
  private readonly takeoverPollIntervalMs: number;
  private readonly maxLogEntries: number;
  private readonly actionTimeoutMs: number;
  private readonly cdpUrl: string | null;
  private readonly cdpConnector?: (url: string) => Promise<Browser>;
  private readonly browserLauncher?: () => Promise<Browser>;

  private browser: Browser | null = null;
  private context: BrowserContext | null = null;
  private page: Page | null = null;
  private attachedOverCDP = false;
  private launchPromise: Promise<Page> | null = null;
  private readonly attachedPages = new WeakSet<Page>();

  private readonly consoleLogs: ConsoleLogEntry[] = [];
  private readonly networkFailures: NetworkFailureEntry[] = [];

  constructor(options: BrowserControllerOptions) {
    this.client = options.client;
    this.headless =
      options.headless ?? process.env.LITCHI_BROWSER_HEADLESS === "1";
    this.viewport = options.viewport ?? { ...DEFAULT_VIEWPORT };
    this.takeoverPollIntervalMs =
      options.takeoverPollIntervalMs ?? DEFAULT_TAKEOVER_POLL_MS;
    this.maxLogEntries = options.maxLogEntries ?? DEFAULT_MAX_LOG_ENTRIES;
    this.actionTimeoutMs = options.actionTimeoutMs ?? DEFAULT_ACTION_TIMEOUT_MS;
    this.cdpUrl = resolveCdpUrl(options, this.headless);
    this.cdpConnector = options.cdpConnector;
    this.browserLauncher = options.browserLauncher;
  }

  isAttachedOverCDP(): boolean {
    return this.attachedOverCDP;
  }

  async waitWhileTakeoverActive(signal?: AbortSignal): Promise<void> {
    while (await this.client.isTakeoverActive()) {
      await sleep(this.takeoverPollIntervalMs, signal);
    }
  }

  async navigate(url: string): Promise<NavigateResult> {
    await this.waitWhileTakeoverActive();
    const page = await this.ensurePage();
    await this.maybeBringToFront(page);
    const response = await page.goto(url, {
      waitUntil: "domcontentloaded",
      timeout: this.actionTimeoutMs,
    });
    return {
      url: page.url(),
      title: await page.title(),
      status: response?.status() ?? null,
    };
  }

  async snapshot(): Promise<PageSnapshot> {
    const page = await this.ensurePage();
    return page.evaluate(
      ({ maxTextChars, maxElements }) => {
        const escapeAttrValue = (val: string): string =>
          val.replace(/\\/g, "\\\\").replace(/"/g, '\\"');

        const isUniqueSelector = (sel: string): boolean => {
          try {
            return document.querySelectorAll(sel).length === 1;
          } catch {
            return false;
          }
        };

        const buildSelector = (el: Element): string => {
          const tag = el.tagName.toLowerCase();

          const id = el.getAttribute("id");
          if (id && id.trim().length > 0) {
            const escapedId =
              typeof CSS !== "undefined" && typeof CSS.escape === "function"
                ? CSS.escape(id)
                : id.replace(/([^\w-])/g, "\\$1");
            const sel = `#${escapedId}`;
            if (isUniqueSelector(sel)) return sel;
          }

          const testId = el.getAttribute("data-testid");
          if (testId) {
            const sel = `[data-testid="${escapeAttrValue(testId)}"]`;
            if (isUniqueSelector(sel)) return sel;
          }

          const name = el.getAttribute("name");
          if (name) {
            const sel = `${tag}[name="${escapeAttrValue(name)}"]`;
            if (isUniqueSelector(sel)) return sel;
          }

          const ariaLabel = el.getAttribute("aria-label");
          if (ariaLabel) {
            const sel = `${tag}[aria-label="${escapeAttrValue(ariaLabel)}"]`;
            if (isUniqueSelector(sel)) return sel;
          }

          const placeholder = el.getAttribute("placeholder");
          if (placeholder) {
            const sel = `${tag}[placeholder="${escapeAttrValue(placeholder)}"]`;
            if (isUniqueSelector(sel)) return sel;
          }

          if (tag === "a") {
            const href = el.getAttribute("href");
            if (href && href.length <= 160) {
              const sel = `a[href="${escapeAttrValue(href)}"]`;
              if (isUniqueSelector(sel)) return sel;
            }
          }

          const parts: string[] = [];
          let cur: Element | null = el;
          while (cur && cur.nodeType === 1 && cur !== document.documentElement) {
            const curTag = cur.tagName.toLowerCase();
            const curId = cur.getAttribute("id");
            if (curId && curId.trim().length > 0) {
              const escapedId =
                typeof CSS !== "undefined" && typeof CSS.escape === "function"
                  ? CSS.escape(curId)
                  : curId.replace(/([^\w-])/g, "\\$1");
              const anchor = `#${escapedId}`;
              if (isUniqueSelector(anchor)) {
                parts.unshift(anchor);
                break;
              }
            }

            let index = 1;
            let sibling = cur.previousElementSibling;
            while (sibling) {
              if (sibling.tagName === cur.tagName) {
                index += 1;
              }
              sibling = sibling.previousElementSibling;
            }
            parts.unshift(`${curTag}:nth-of-type(${index})`);
            const candidate = parts.join(" > ");
            if (isUniqueSelector(candidate)) {
              return candidate;
            }
            cur = cur.parentElement;
          }

          return parts.join(" > ") || tag;
        };

        const isVisible = (el: Element): boolean => {
          const style = window.getComputedStyle(el);
          if (
            style.display === "none" ||
            style.visibility === "hidden" ||
            style.opacity === "0"
          ) {
            return false;
          }
          const rect = el.getBoundingClientRect();
          return rect.width > 0 || rect.height > 0;
        };

        const normalizeText = (raw: string, maxLen: number): string => {
          const compact = raw.replace(/\s+/g, " ").trim();
          if (compact.length <= maxLen) return compact;
          return `${compact.slice(0, maxLen - 3)}...`;
        };

        const rawBodyText = document.body?.innerText ?? "";
        const cleanedText = rawBodyText
          .replace(/\r\n/g, "\n")
          .replace(/\n{3,}/g, "\n\n")
          .trim();
        const boundedText =
          cleanedText.length > maxTextChars
            ? `${cleanedText.slice(0, maxTextChars)}\n... [truncated]`
            : cleanedText;

        const selectorQuery = [
          "a[href]",
          "button",
          "input",
          "select",
          "textarea",
          '[role="button"]',
          '[role="link"]',
          '[role="textbox"]',
          '[role="checkbox"]',
          '[role="radio"]',
          '[role="tab"]',
          '[role="menuitem"]',
          '[contenteditable="true"]',
          "[onclick]",
        ].join(", ");

        const nodes = Array.from(document.querySelectorAll(selectorQuery));
        const interactiveElements: InteractiveElement[] = [];

        for (const el of nodes) {
          if (interactiveElements.length >= maxElements) break;
          if (!isVisible(el)) continue;
          if (
            el instanceof HTMLInputElement &&
            el.type.toLowerCase() === "hidden"
          ) {
            continue;
          }

          const tag = el.tagName.toLowerCase();
          const ariaLabel = el.getAttribute("aria-label");
          const htmlEl = el as HTMLElement;
          let textSource = ariaLabel || htmlEl.innerText || el.textContent || "";
          if (
            !textSource.trim() &&
            el instanceof HTMLInputElement &&
            (el.type === "submit" || el.type === "button" || el.type === "reset")
          ) {
            textSource = el.value;
          }

          interactiveElements.push({
            tag,
            role: el.getAttribute("role"),
            text: normalizeText(textSource, 120),
            id: el.getAttribute("id"),
            name: el.getAttribute("name"),
            href: el.getAttribute("href"),
            placeholder: el.getAttribute("placeholder"),
            selector: buildSelector(el),
          });
        }

        return {
          url: window.location.href,
          title: document.title,
          text: boundedText,
          interactiveElements,
        };
      },
      {
        maxTextChars: MAX_SNAPSHOT_TEXT_CHARS,
        maxElements: MAX_INTERACTIVE_ELEMENTS,
      },
    );
  }

  async click(selector: string): Promise<PageActionResult> {
    await this.waitWhileTakeoverActive();
    const page = await this.ensurePage();
    await this.maybeBringToFront(page);
    await page.locator(selector).first().click({ timeout: this.actionTimeoutMs });
    await page.waitForLoadState("domcontentloaded", { timeout: 2_000 }).catch(() => {});
    return {
      url: page.url(),
      title: await page.title(),
    };
  }

  async type(
    selector: string,
    text: string,
    options: TypeOptions = {},
  ): Promise<PageActionResult> {
    await this.waitWhileTakeoverActive();
    const page = await this.ensurePage();
    await this.maybeBringToFront(page);
    const locator = page.locator(selector).first();

    if (options.clear) {
      await locator.fill(text, { timeout: this.actionTimeoutMs });
    } else {
      await locator.click({ timeout: this.actionTimeoutMs });
      if (text.length > 0) {
        await locator.pressSequentially(text, { timeout: this.actionTimeoutMs });
      }
    }

    if (options.submit) {
      await locator.press("Enter", { timeout: this.actionTimeoutMs });
      await page.waitForLoadState("domcontentloaded", { timeout: 2_000 }).catch(() => {});
    }

    return {
      url: page.url(),
      title: await page.title(),
    };
  }

  async press(key: string): Promise<PageActionResult> {
    await this.waitWhileTakeoverActive();
    const page = await this.ensurePage();
    await this.maybeBringToFront(page);
    await page.keyboard.press(key);
    await page.waitForLoadState("domcontentloaded", { timeout: 2_000 }).catch(() => {});
    return {
      url: page.url(),
      title: await page.title(),
    };
  }

  async screenshot(options: ScreenshotOptions = {}): Promise<ScreenshotResult> {
    const page = await this.ensurePage();
    const buffer = await page.screenshot({
      type: "png",
      fullPage: Boolean(options.fullPage),
      timeout: this.actionTimeoutMs,
    });
    return {
      buffer,
      url: page.url(),
      title: await page.title(),
    };
  }

  getConsoleLogs(limit?: number): ConsoleLogEntry[] {
    if (limit !== undefined && limit > 0) {
      return this.consoleLogs.slice(-limit);
    }
    return [...this.consoleLogs];
  }

  getNetworkLogs(limit?: number): NetworkFailureEntry[] {
    if (limit !== undefined && limit > 0) {
      return this.networkFailures.slice(-limit);
    }
    return [...this.networkFailures];
  }

  async close(): Promise<void> {
    const browser = this.browser;
    const context = this.context;
    const attachedOverCDP = this.attachedOverCDP;
    this.page = null;
    this.context = null;
    this.browser = null;
    this.launchPromise = null;
    this.attachedOverCDP = false;

    if (!attachedOverCDP && context) {
      await context.close().catch(() => {});
    }
    if (browser) {
      await browser.close().catch(() => {});
    }
  }

  private async ensurePage(): Promise<Page> {
    if (
      this.browser &&
      this.browser.isConnected() &&
      this.context &&
      this.page &&
      !this.page.isClosed()
    ) {
      if (this.attachedOverCDP) {
        const candidates = this.getOpenCandidatePages(this.context);
        for (const p of candidates) {
          this.attachPageListeners(p);
        }
        if (candidates.length > 1 && !(await this.isPageVisible(this.page))) {
          for (const candidate of candidates) {
            if (candidate !== this.page && (await this.isPageVisible(candidate))) {
              this.page = candidate;
              break;
            }
          }
        }
      }
      return this.page;
    }

    if (this.launchPromise) {
      return this.launchPromise;
    }

    this.launchPromise = this.launchOrRecoverPage().finally(() => {
      this.launchPromise = null;
    });

    return this.launchPromise;
  }

  private async launchOrRecoverPage(): Promise<Page> {
    if (!this.browser || !this.browser.isConnected()) {
      this.context = null;
      this.page = null;
      this.attachedOverCDP = false;

      if (this.cdpUrl && !this.headless) {
        try {
          this.browser = this.cdpConnector
            ? await this.cdpConnector(this.cdpUrl)
            : await chromium.connectOverCDP(this.cdpUrl, {
                timeout: DEFAULT_CDP_CONNECT_TIMEOUT_MS,
              });
          this.attachedOverCDP = true;
        } catch (err) {
          this.attachedOverCDP = false;
          console.error(
            `[litchi-mcp] CDP attach to ${this.cdpUrl} failed, falling back to launching Chromium:`,
            err instanceof Error ? err.message : String(err),
          );
        }
      }

      if (!this.browser) {
        this.attachedOverCDP = false;
        this.browser = this.browserLauncher
          ? await this.browserLauncher()
          : await chromium.launch({
              headless: this.headless,
              args: [...CHROMIUM_LAUNCH_ARGS],
            });
      }

      this.browser.on("disconnected", () => {
        this.browser = null;
        this.context = null;
        this.page = null;
        this.attachedOverCDP = false;
      });
    }

    if (!this.context) {
      if (this.attachedOverCDP) {
        const existingContexts =
          typeof this.browser.contexts === "function"
            ? this.browser.contexts()
            : [];
        this.context =
          existingContexts[0] ??
          (await this.browser.newContext({
            viewport: null,
          }));
      } else {
        this.context = await this.browser.newContext({
          viewport: { ...this.viewport },
        });
      }
      this.context.on("page", (newPage) => {
        this.attachPageListeners(newPage);
      });
      for (const existingPage of this.context.pages()) {
        if (!existingPage.isClosed()) {
          this.attachPageListeners(existingPage);
        }
      }
    }

    if (!this.page || this.page.isClosed()) {
      if (this.attachedOverCDP) {
        this.page = await this.pickBestCDPPage(this.context);
      } else {
        const openPages = this.context.pages().filter((p) => !p.isClosed());
        this.page =
          openPages[openPages.length - 1] ?? (await this.context.newPage());
      }
    }

    this.attachPageListeners(this.page);
    return this.page;
  }

  private getOpenCandidatePages(context: BrowserContext): Page[] {
    return context
      .pages()
      .filter((p) => !p.isClosed() && !p.url().startsWith("devtools://"));
  }

  private async pickBestCDPPage(context: BrowserContext): Promise<Page> {
    const candidates = this.getOpenCandidatePages(context);
    for (const p of candidates) {
      this.attachPageListeners(p);
    }
    if (candidates.length === 0) {
      return context.newPage();
    }

    for (const p of candidates) {
      if (await this.isPageVisible(p)) {
        return p;
      }
    }

    for (let i = candidates.length - 1; i >= 0; i -= 1) {
      const candidate = candidates[i]!;
      if (!isBlankPageUrl(candidate.url())) {
        return candidate;
      }
    }

    return candidates[candidates.length - 1]!;
  }

  private async isPageVisible(page: Page): Promise<boolean> {
    let timer: ReturnType<typeof setTimeout> | undefined;
    try {
      const result = await Promise.race([
        page.evaluate(() => document.visibilityState === "visible"),
        new Promise<boolean>((resolve) => {
          timer = setTimeout(() => resolve(false), PAGE_VISIBILITY_CHECK_TIMEOUT_MS);
        }),
      ]);
      return result === true;
    } catch {
      return false;
    } finally {
      if (timer !== undefined) {
        clearTimeout(timer);
      }
    }
  }

  private async maybeBringToFront(page: Page): Promise<void> {
    if (this.attachedOverCDP && typeof page.bringToFront === "function") {
      await page.bringToFront().catch(() => {});
    }
  }

  private attachPageListeners(page: Page): void {
    if (this.attachedPages.has(page)) return;
    this.attachedPages.add(page);

    page.on("console", (msg: ConsoleMessage) => {
      pushRing(
        this.consoleLogs,
        {
          type: msg.type(),
          text: msg.text(),
          timestamp: new Date().toISOString(),
        },
        this.maxLogEntries,
      );
    });

    page.on("pageerror", (err: Error) => {
      pushRing(
        this.consoleLogs,
        {
          type: "pageerror",
          text: err.stack ?? err.message ?? String(err),
          timestamp: new Date().toISOString(),
        },
        this.maxLogEntries,
      );
    });

    page.on("response", (res: Response) => {
      const status = res.status();
      if (status >= 400) {
        pushRing(
          this.networkFailures,
          {
            url: res.url(),
            method: res.request().method(),
            status,
            failure: res.statusText() || `HTTP ${status}`,
            timestamp: new Date().toISOString(),
          },
          this.maxLogEntries,
        );
      }
    });

    page.on("requestfailed", (req: Request) => {
      pushRing(
        this.networkFailures,
        {
          url: req.url(),
          method: req.method(),
          status: null,
          failure: req.failure()?.errorText ?? "requestfailed",
          timestamp: new Date().toISOString(),
        },
        this.maxLogEntries,
      );
    });
  }
}
