#!/usr/bin/env node
import { realpathSync } from "node:fs";
import { open } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { StdioServerTransport } from "@modelcontextprotocol/sdk/server/stdio.js";
import { z } from "zod";
import {
  BrowserController,
  type BrowserBackend,
  type PageSnapshot,
} from "./browser.js";
import {
  LitchiInternalClient,
  type InternalApiClient,
} from "./client.js";

export interface LitchiMcpDeps {
  client: InternalApiClient;
  browser: BrowserBackend;
}

function formatError(err: unknown): string {
  if (err instanceof Error) return err.message;
  return String(err);
}

function textResult(text: string) {
  return {
    content: [{ type: "text" as const, text }],
  };
}

function errorResult(err: unknown) {
  return {
    isError: true,
    content: [{ type: "text" as const, text: `Error: ${formatError(err)}` }],
  };
}

export type ArtifactKind = "screenshot" | "video" | "log" | "report";

export const MAX_ARTIFACT_BYTES = 10 * 1024 * 1024; // 10 MiB

const MIME_BY_EXTENSION: Record<string, string> = {
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".webp": "image/webp",
  ".gif": "image/gif",
  ".svg": "image/svg+xml",
  ".bmp": "image/bmp",
  ".ico": "image/x-icon",
  ".webm": "video/webm",
  ".mp4": "video/mp4",
  ".mov": "video/quicktime",
  ".mkv": "video/x-matroska",
  ".log": "text/plain",
  ".txt": "text/plain",
  ".html": "text/html",
  ".htm": "text/html",
  ".md": "text/markdown",
  ".markdown": "text/markdown",
  ".csv": "text/csv",
  ".css": "text/css",
  ".js": "text/javascript",
  ".mjs": "text/javascript",
  ".ts": "text/typescript",
  ".xml": "application/xml",
  ".yaml": "application/yaml",
  ".yml": "application/yaml",
  ".json": "application/json",
  ".ndjson": "application/json",
  ".jsonl": "application/json",
  ".har": "application/json",
  ".pdf": "application/pdf",
  ".zip": "application/zip",
  ".gz": "application/gzip",
  ".tgz": "application/gzip",
};

export function inferMimeType(filePath: string, name?: string): string {
  const pathExt = path.extname(filePath).toLowerCase();
  if (pathExt && MIME_BY_EXTENSION[pathExt]) {
    return MIME_BY_EXTENSION[pathExt]!;
  }
  if (name) {
    const nameExt = path.extname(name).toLowerCase();
    if (nameExt && MIME_BY_EXTENSION[nameExt]) {
      return MIME_BY_EXTENSION[nameExt]!;
    }
  }
  return "application/octet-stream";
}

export function inferArtifactKind(
  mimeType: string,
  filePath: string,
  name?: string,
): ArtifactKind {
  if (mimeType.startsWith("image/")) return "screenshot";
  if (mimeType.startsWith("video/")) return "video";
  const ext = (
    path.extname(filePath) || (name ? path.extname(name) : "")
  ).toLowerCase();
  if (ext === ".log" || ext === ".txt") return "log";
  return "report";
}

export async function readBoundedFile(
  filePath: string,
  maxBytes: number = MAX_ARTIFACT_BYTES,
): Promise<Buffer> {
  const fh = await open(filePath, "r");
  try {
    const stats = await fh.stat();
    if (!stats.isFile()) {
      throw new Error(`Path is not a regular file: ${filePath}`);
    }
    if (stats.size > maxBytes) {
      throw new Error(
        `Artifact file exceeds maximum allowed size of ${maxBytes} bytes (got ${stats.size} bytes)`,
      );
    }

    const chunks: Buffer[] = [];
    let totalBytes = 0;
    const chunkSize = 64 * 1024;

    while (true) {
      const remainingAllowance = maxBytes - totalBytes + 1;
      const toRead = Math.min(chunkSize, remainingAllowance);
      const buf = Buffer.allocUnsafe(toRead);
      const { bytesRead } = await fh.read(buf, 0, toRead, null);
      if (bytesRead === 0) break;

      totalBytes += bytesRead;
      if (totalBytes > maxBytes) {
        throw new Error(
          `Artifact file exceeds maximum allowed size of ${maxBytes} bytes`,
        );
      }
      chunks.push(bytesRead === buf.length ? buf : buf.subarray(0, bytesRead));
    }

    return Buffer.concat(chunks, totalBytes);
  } finally {
    await fh.close();
  }
}

export function sanitizeScreenshotName(label?: string): string {
  const cleaned = (label ?? "")
    .trim()
    .toLowerCase()
    .replace(/\.png$/i, "")
    .replace(/[^a-z0-9._-]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 64);

  if (cleaned.length > 0) {
    return `${cleaned}.png`;
  }
  const stamp = new Date().toISOString().replace(/[:.]/g, "-");
  return `screenshot-${stamp}.png`;
}

function formatSnapshot(snap: PageSnapshot): string {
  const lines: string[] = [
    `URL: ${snap.url}`,
    `Title: ${snap.title || "(untitled)"}`,
    "",
    "Visible text:",
    snap.text || "(empty)",
    "",
    `Interactive elements (${snap.interactiveElements.length}):`,
  ];

  if (snap.interactiveElements.length === 0) {
    lines.push("  (none)");
  } else {
    for (const [idx, el] of snap.interactiveElements.entries()) {
      const attrs: string[] = [`selector=${JSON.stringify(el.selector)}`];
      if (el.role) attrs.push(`role=${JSON.stringify(el.role)}`);
      if (el.id) attrs.push(`id=${JSON.stringify(el.id)}`);
      if (el.name) attrs.push(`name=${JSON.stringify(el.name)}`);
      if (el.placeholder) attrs.push(`placeholder=${JSON.stringify(el.placeholder)}`);
      if (el.href) attrs.push(`href=${JSON.stringify(el.href)}`);
      const labelPart = el.text ? ` ${JSON.stringify(el.text)}` : "";
      lines.push(`  [${idx + 1}] <${el.tag}>${labelPart} (${attrs.join(", ")})`);
    }
  }

  return lines.join("\n");
}

export function createLitchiMcpServer(deps: LitchiMcpDeps): McpServer {
  const { client, browser } = deps;

  const server = new McpServer({
    name: "litchi-mcp",
    version: "0.1.0",
  });

  // 1. browser_navigate
  server.registerTool(
    "browser_navigate",
    {
      description:
        "Navigate the VM Chromium browser to a URL (including http://localhost:<port>). Waits automatically if the human operator currently has Browser Takeover active.",
      inputSchema: {
        url: z.string().min(1).describe("The URL to navigate to."),
      },
    },
    async ({ url }) => {
      try {
        const res = await browser.navigate(url);
        return textResult(
          JSON.stringify(
            {
              url: res.url,
              title: res.title,
              status: res.status,
            },
            null,
            2,
          ),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 2. browser_snapshot
  server.registerTool(
    "browser_snapshot",
    {
      description:
        "Capture the current page URL, title, bounded visible text summary, and a compact list of interactive elements with suggested CSS selectors.",
      inputSchema: {},
    },
    async () => {
      try {
        const snap = await browser.snapshot();
        return textResult(formatSnapshot(snap));
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 3. browser_click
  server.registerTool(
    "browser_click",
    {
      description:
        "Click an element matching the given CSS/Playwright selector. Waits automatically if Browser Takeover is active.",
      inputSchema: {
        selector: z
          .string()
          .min(1)
          .describe("CSS selector or Playwright locator for the target element."),
      },
    },
    async ({ selector }) => {
      try {
        const res = await browser.click(selector);
        return textResult(
          JSON.stringify(
            {
              clicked: selector,
              url: res.url,
              title: res.title,
            },
            null,
            2,
          ),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 4. browser_type
  server.registerTool(
    "browser_type",
    {
      description:
        "Type text into an input/editable element matching the selector, with optional clear and Enter submit. Waits automatically if Browser Takeover is active.",
      inputSchema: {
        selector: z
          .string()
          .min(1)
          .describe("CSS selector or Playwright locator for the input element."),
        text: z.string().describe("Text to enter into the element."),
        clear: z
          .boolean()
          .optional()
          .describe("Clear existing value before typing (uses fill)."),
        submit: z
          .boolean()
          .optional()
          .describe("Press Enter after typing to submit."),
      },
    },
    async ({ selector, text, clear, submit }) => {
      try {
        const res = await browser.type(selector, text, { clear, submit });
        return textResult(
          JSON.stringify(
            {
              selector,
              typedLength: text.length,
              cleared: Boolean(clear),
              submitted: Boolean(submit),
              url: res.url,
              title: res.title,
            },
            null,
            2,
          ),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 5. browser_press
  server.registerTool(
    "browser_press",
    {
      description:
        "Press a keyboard key (e.g. Enter, Escape, Tab, ArrowDown, Control+a). Waits automatically if Browser Takeover is active.",
      inputSchema: {
        key: z.string().min(1).describe("Playwright key name or shortcut."),
      },
    },
    async ({ key }) => {
      try {
        const res = await browser.press(key);
        return textResult(
          JSON.stringify(
            {
              pressed: key,
              url: res.url,
              title: res.title,
            },
            null,
            2,
          ),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 6. browser_screenshot
  server.registerTool(
    "browser_screenshot",
    {
      description:
        "Capture a PNG screenshot of the browser, upload it as a session artifact to litchi-vm-agent, and return the artifact URL and summary.",
      inputSchema: {
        label: z
          .string()
          .optional()
          .describe("Optional human-readable label for the screenshot artifact."),
        full_page: z
          .boolean()
          .optional()
          .describe("Capture the full scrollable page instead of the viewport."),
      },
    },
    async ({ label, full_page }) => {
      try {
        const shot = await browser.screenshot({ fullPage: full_page });
        const artifactName = sanitizeScreenshotName(label);
        const uploaded = await client.uploadArtifact(
          artifactName,
          "screenshot",
          "image/png",
          shot.buffer,
        );
        return textResult(
          JSON.stringify(
            {
              artifact_id: uploaded.artifact_id,
              url: uploaded.url,
              name: artifactName,
              label: label ?? artifactName,
              bytes: shot.buffer.byteLength,
              page_url: shot.url,
              page_title: shot.title,
              full_page: Boolean(full_page),
            },
            null,
            2,
          ),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 7. browser_console_logs
  server.registerTool(
    "browser_console_logs",
    {
      description:
        "Return recent browser console messages and uncaught page errors (ring buffer of up to 100 entries).",
      inputSchema: {
        limit: z
          .number()
          .int()
          .positive()
          .max(100)
          .optional()
          .describe("Maximum number of most recent entries to return."),
      },
    },
    async ({ limit }) => {
      try {
        const logs = browser.getConsoleLogs(limit);
        return textResult(
          JSON.stringify({ count: logs.length, entries: logs }, null, 2),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 8. browser_network_logs
  server.registerTool(
    "browser_network_logs",
    {
      description:
        "Return recent failed network requests (HTTP status >= 400 or transport failures, ring buffer of up to 100 entries).",
      inputSchema: {
        limit: z
          .number()
          .int()
          .positive()
          .max(100)
          .optional()
          .describe("Maximum number of most recent entries to return."),
      },
    },
    async ({ limit }) => {
      try {
        const logs = browser.getNetworkLogs(limit);
        return textResult(
          JSON.stringify({ count: logs.length, entries: logs }, null, 2),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 9. litchi_report_progress
  server.registerTool(
    "litchi_report_progress",
    {
      description:
        "Report the current task phase and concise progress summary to the Open Litchi Control Plane timeline.",
      inputSchema: {
        phase: z
          .string()
          .min(1)
          .describe("Short phase label (e.g. setup, implementing, verifying)."),
        summary: z
          .string()
          .min(1)
          .describe("Concise human-readable progress summary."),
      },
    },
    async ({ phase, summary }) => {
      try {
        await client.reportProgress(phase, summary);
        return textResult(
          JSON.stringify({ ok: true, phase, summary }, null, 2),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 10. litchi_request_human_input
  server.registerTool(
    "litchi_request_human_input",
    {
      description:
        "Pause and request help or a decision from the human operator (for 2FA, login via Browser Takeover, or ambiguous requirements). Blocks until the operator replies.",
      inputSchema: {
        question: z
          .string()
          .min(1)
          .describe("Clear question or instruction for the human operator."),
        reason: z
          .string()
          .optional()
          .describe("Optional context explaining why human help is needed."),
        needs_browser_takeover: z
          .boolean()
          .optional()
          .describe(
            "Set true when the operator should use live Browser Takeover (noVNC) before replying.",
          ),
      },
    },
    async ({ question, reason, needs_browser_takeover }) => {
      try {
        const res = await client.requestHumanInput(
          question,
          reason,
          needs_browser_takeover,
        );
        return textResult(
          JSON.stringify(
            {
              request_id: res.request_id,
              reply: res.reply,
            },
            null,
            2,
          ),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 11. litchi_register_preview
  server.registerTool(
    "litchi_register_preview",
    {
      description:
        "Register a local HTTP service port running inside the VM so the operator can open an authenticated preview link from the Control Plane UI.",
      inputSchema: {
        name: z
          .string()
          .min(1)
          .describe("Short preview name (e.g. web, api, storybook)."),
        port: z
          .number()
          .int()
          .min(1)
          .max(65535)
          .describe("TCP port listening on localhost inside the VM."),
      },
    },
    async ({ name, port }) => {
      try {
        const res = await client.registerPreview(name, port);
        return textResult(
          JSON.stringify(
            {
              preview_id: res.preview_id,
              path: res.path,
              name,
              port,
            },
            null,
            2,
          ),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  // 12. litchi_save_artifact
  server.registerTool(
    "litchi_save_artifact",
    {
      description:
        "Read a local file inside the VM (up to 10 MiB), infer its MIME type from extension, and upload it as a session artifact to litchi-vm-agent.",
      inputSchema: {
        name: z
          .string()
          .min(1)
          .describe(
            "Artifact file/display name (e.g. test-report.html, build.log).",
          ),
        path: z
          .string()
          .min(1)
          .describe("Local path to the file inside the VM (max 10 MiB)."),
        kind: z
          .enum(["screenshot", "video", "log", "report"])
          .optional()
          .describe(
            "Artifact category: screenshot, video, log, or report (inferred if omitted).",
          ),
      },
    },
    async ({ name, path: filePath, kind }) => {
      try {
        const data = await readBoundedFile(filePath, MAX_ARTIFACT_BYTES);
        const mimeType = inferMimeType(filePath, name);
        const resolvedKind = kind ?? inferArtifactKind(mimeType, filePath, name);
        const uploaded = await client.uploadArtifact(
          name,
          resolvedKind,
          mimeType,
          data,
        );
        return textResult(
          JSON.stringify(
            {
              artifact_id: uploaded.artifact_id,
              url: uploaded.url,
              name,
              kind: resolvedKind,
              mime_type: mimeType,
              bytes: data.byteLength,
              path: filePath,
            },
            null,
            2,
          ),
        );
      } catch (err) {
        return errorResult(err);
      }
    },
  );

  return server;
}

async function main(): Promise<void> {
  const client = new LitchiInternalClient();
  const browser = new BrowserController({ client });
  const server = createLitchiMcpServer({ client, browser });
  const transport = new StdioServerTransport();

  let shuttingDown = false;
  const shutdown = async () => {
    if (shuttingDown) return;
    shuttingDown = true;
    try {
      await browser.close();
    } catch (err) {
      console.error("[litchi-mcp] error closing browser:", err);
    }
    try {
      await server.close();
    } catch (err) {
      console.error("[litchi-mcp] error closing MCP server:", err);
    }
  };

  process.on("SIGINT", () => {
    void shutdown().finally(() => process.exit(0));
  });
  process.on("SIGTERM", () => {
    void shutdown().finally(() => process.exit(0));
  });

  await server.connect(transport);
}

function isMainModule(): boolean {
  const entry = process.argv[1];
  if (!entry) return false;
  try {
    return realpathSync(fileURLToPath(import.meta.url)) === realpathSync(entry);
  } catch {
    return false;
  }
}

if (isMainModule()) {
  main().catch((err) => {
    console.error("[litchi-mcp] fatal error:", err);
    process.exit(1);
  });
}
