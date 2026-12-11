import http from "node:http";
import https from "node:https";

export interface LitchiClientOptions {
  baseUrl?: string;
  token?: string;
  defaultTimeoutMs?: number;
  humanRequestTimeoutMs?: number;
}

export interface ArtifactUploadResult {
  artifact_id: string;
  url: string;
}

export interface PreviewRegisterResult {
  preview_id: string;
  path: string;
}

export interface HumanInputResult {
  request_id: string;
  reply: string;
}

export interface TakeoverStateResult {
  active: boolean;
}

export interface InternalApiClient {
  reportProgress(phase: string, summary: string): Promise<void>;
  uploadArtifact(
    name: string,
    kind: string,
    mimeType: string,
    data: Buffer,
  ): Promise<ArtifactUploadResult>;
  registerPreview(name: string, port: number): Promise<PreviewRegisterResult>;
  requestHumanInput(
    question: string,
    reason?: string,
    needsBrowserTakeover?: boolean,
  ): Promise<HumanInputResult>;
  isTakeoverActive(): Promise<boolean>;
}

const DEFAULT_INTERNAL_URL = "http://127.0.0.1:9101";
const DEFAULT_TIMEOUT_MS = 30_000;
const DEFAULT_HUMAN_REQUEST_TIMEOUT_MS = 30 * 60 * 1000; // 30 minutes

export class LitchiInternalError extends Error {
  readonly statusCode: number;
  readonly path: string;
  readonly responseBody: string;

  constructor(path: string, statusCode: number, responseBody: string) {
    const snippet = responseBody.trim().slice(0, 500);
    super(
      `litchi-vm-agent ${path} failed with HTTP ${statusCode}${snippet ? `: ${snippet}` : ""}`,
    );
    this.name = "LitchiInternalError";
    this.statusCode = statusCode;
    this.path = path;
    this.responseBody = responseBody;
  }
}

export class LitchiInternalClient implements InternalApiClient {
  readonly baseUrl: string;
  private readonly token: string;
  private readonly defaultTimeoutMs: number;
  private readonly humanRequestTimeoutMs: number;

  constructor(options: LitchiClientOptions = {}) {
    const rawUrl =
      options.baseUrl ??
      process.env.LITCHI_INTERNAL_URL ??
      DEFAULT_INTERNAL_URL;
    this.baseUrl = rawUrl.replace(/\/+$/, "");
    this.token = options.token ?? process.env.LITCHI_INTERNAL_TOKEN ?? "";
    this.defaultTimeoutMs = options.defaultTimeoutMs ?? DEFAULT_TIMEOUT_MS;
    this.humanRequestTimeoutMs =
      options.humanRequestTimeoutMs ?? DEFAULT_HUMAN_REQUEST_TIMEOUT_MS;
  }

  async reportProgress(phase: string, summary: string): Promise<void> {
    await this.requestJson<unknown>(
      "POST",
      "/internal/progress",
      { phase, summary },
      this.defaultTimeoutMs,
    );
  }

  async uploadArtifact(
    name: string,
    kind: string,
    mimeType: string,
    data: Buffer,
  ): Promise<ArtifactUploadResult> {
    const res = await this.requestJson<ArtifactUploadResult>(
      "POST",
      "/internal/artifact",
      {
        name,
        kind,
        mime_type: mimeType,
        data_b64: data.toString("base64"),
      },
      this.defaultTimeoutMs,
    );
    return {
      artifact_id: String(res.artifact_id ?? ""),
      url: String(res.url ?? ""),
    };
  }

  async registerPreview(
    name: string,
    port: number,
  ): Promise<PreviewRegisterResult> {
    const res = await this.requestJson<PreviewRegisterResult>(
      "POST",
      "/internal/preview",
      { name, port },
      this.defaultTimeoutMs,
    );
    return {
      preview_id: String(res.preview_id ?? ""),
      path: String(res.path ?? ""),
    };
  }

  async requestHumanInput(
    question: string,
    reason?: string,
    needsBrowserTakeover?: boolean,
  ): Promise<HumanInputResult> {
    const res = await this.requestJson<HumanInputResult>(
      "POST",
      "/internal/human-request",
      {
        question,
        reason: reason ?? "",
        needs_browser_takeover: Boolean(needsBrowserTakeover),
      },
      this.humanRequestTimeoutMs,
    );
    return {
      request_id: String(res.request_id ?? ""),
      reply: String(res.reply ?? ""),
    };
  }

  async isTakeoverActive(): Promise<boolean> {
    const res = await this.requestJson<TakeoverStateResult>(
      "GET",
      "/internal/takeover-state",
      undefined,
      this.defaultTimeoutMs,
    );
    return Boolean(res?.active);
  }

  private requestJson<T>(
    method: "GET" | "POST",
    path: string,
    body: unknown,
    timeoutMs: number,
  ): Promise<T> {
    return new Promise<T>((resolve, reject) => {
      const targetUrl = new URL(`${this.baseUrl}${path}`);
      const transport = targetUrl.protocol === "https:" ? https : http;
      const payload =
        body !== undefined ? Buffer.from(JSON.stringify(body), "utf8") : null;

      const headers: Record<string, string | number> = {
        Accept: "application/json",
        Authorization: `Bearer ${this.token}`,
      };
      if (payload !== null) {
        headers["Content-Type"] = "application/json";
        headers["Content-Length"] = payload.byteLength;
      }

      const req = transport.request(
        targetUrl,
        {
          method,
          headers,
        },
        (res) => {
          const chunks: Buffer[] = [];
          res.on("data", (chunk: Buffer | string) => {
            chunks.push(
              typeof chunk === "string" ? Buffer.from(chunk, "utf8") : chunk,
            );
          });
          res.on("end", () => {
            const rawText = Buffer.concat(chunks).toString("utf8");
            const statusCode = res.statusCode ?? 0;

            if (statusCode < 200 || statusCode >= 300) {
              reject(new LitchiInternalError(path, statusCode, rawText));
              return;
            }

            if (rawText.trim().length === 0) {
              resolve({} as T);
              return;
            }

            try {
              resolve(JSON.parse(rawText) as T);
            } catch (err) {
              reject(
                new Error(
                  `Failed to parse JSON response from ${path}: ${(err as Error).message}`,
                ),
              );
            }
          });
          res.on("error", reject);
        },
      );

      req.setTimeout(timeoutMs, () => {
        req.destroy(
          new Error(
            `Request to litchi-vm-agent ${method} ${path} timed out after ${timeoutMs}ms`,
          ),
        );
      });

      req.on("error", reject);

      if (payload !== null) {
        req.write(payload);
      }
      req.end();
    });
  }
}
