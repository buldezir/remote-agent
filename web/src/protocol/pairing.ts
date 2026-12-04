import type { PairResult } from "./models";
import { RPCError } from "./rpc";

/** A parsed `remoteagent://pair?...` link from `rad pair`, or one of the
 *  servers in a `remoteagent://pairall?...` link. */
export interface PairingLink {
  name: string;
  code: string;
  urls: string[];
}

/** The base URLs among `urls` that clients use: http(s), with a host and no
 *  path, without a trailing slash. */
function usableURLs(urls: unknown[]): string[] {
  return urls
    .filter((u): u is string => typeof u === "string")
    .map((u) => u.replace(/\/+$/, ""))
    .filter((u) => /^https?:\/\/[^/]+$/.test(u));
}

/** The query of a `remoteagent://<host>?…` link, if `s` is one. */
function linkQuery(s: string, host: string): URLSearchParams | undefined {
  const prefix = `remoteagent://${host}`;
  if (!s.startsWith(prefix)) return undefined;
  const rest = s.slice(prefix.length).replace(/^\//, "");
  if (!rest.startsWith("?")) return undefined;
  return new URLSearchParams(rest.slice(1));
}

export function parsePairingLink(text: string): PairingLink | undefined {
  const params = linkQuery(text.trim(), "pair");
  if (!params) return undefined;
  const code = params.get("code");
  if (!code) return undefined;
  const urls = usableURLs(params.getAll("url"));
  if (urls.length === 0) return undefined;
  return { name: params.get("name") || "Server", code, urls };
}

/** Bytes of base64url, padded or not, as UTF-8 text. */
function base64urlText(s: string): string | undefined {
  if (!/^[A-Za-z0-9_-]*={0,2}$/.test(s)) return undefined;
  const b64 = s.replace(/=+$/, "").replace(/-/g, "+").replace(/_/g, "/");
  if (b64.length % 4 === 1) return undefined;
  try {
    const bin = atob(b64 + "=".repeat((4 - (b64.length % 4)) % 4));
    const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
    return new TextDecoder("utf-8", { fatal: true }).decode(bytes);
  } catch {
    return undefined;
  }
}

/** The servers in a `remoteagent://pairall?v=1&d=<base64url of JSON
 *  [{n, c, u}]>` link, which pairs with several servers at once (see
 *  "Pairing" in PROTOCOL.md). Entries without a code or a usable URL are
 *  left out; a link without any is no link. */
export function parsePairingBundle(text: string): PairingLink[] | undefined {
  const params = linkQuery(text.trim(), "pairall");
  if (!params || params.get("v") !== "1") return undefined;
  const json = base64urlText(params.get("d") ?? "");
  if (json === undefined) return undefined;
  let entries: unknown;
  try {
    entries = JSON.parse(json);
  } catch {
    return undefined;
  }
  if (!Array.isArray(entries)) return undefined;
  const links: PairingLink[] = [];
  for (const e of entries) {
    if (!e || typeof e !== "object") continue;
    const { n, c, u } = e as { n?: unknown; c?: unknown; u?: unknown };
    if (typeof c !== "string" || !c) continue;
    const urls = usableURLs(Array.isArray(u) ? u : []);
    if (urls.length === 0) continue;
    links.push({ name: typeof n === "string" && n ? n : "Server", code: c, urls });
  }
  return links.length > 0 ? links : undefined;
}

/** The servers a pairing link of either kind pairs with: one for a `pair`
 *  link, any number for a `pairall` one. */
export function parsePairingLinks(text: string): PairingLink[] | undefined {
  const one = parsePairingLink(text);
  return one ? [one] : parsePairingBundle(text);
}

/** The link in a page address's fragment, as `rad pair --web` prints it:
 *  `#pair=<link, URL-encoded>`. */
export function pairingLinkInHash(hash: string): string | undefined {
  const m = /^#?pair=(.+)$/.exec(hash);
  if (!m) return undefined;
  try {
    return decodeURIComponent(m[1]);
  } catch {
    return undefined;
  }
}

export function pairingLinkString(l: PairingLink): string {
  const p = new URLSearchParams({ name: l.name, code: l.code });
  for (const u of l.urls) p.append("url", u);
  return "remoteagent://pair?" + p.toString().replace(/\+/g, "%20");
}

/** The server's id from `GET /v1/health`, at the first of its URLs that
 *  answers; undefined when none does in time. */
export async function serverIdAt(urls: string[], timeoutMs = 3000): Promise<string | undefined> {
  for (const base of urls) {
    try {
      const r = await fetch(base + "/v1/health", { signal: AbortSignal.timeout(timeoutMs) });
      if (!r.ok) continue;
      const body = await r.json();
      if (typeof body?.serverId === "string" && body.serverId) return body.serverId;
    } catch {
      // Unreachable, or not rad: try the next one.
    }
  }
  return undefined;
}

/** Redeems the pairing code against each URL in order. Returns the result
 *  and the URL that worked. */
export async function pair(link: PairingLink, deviceName: string): Promise<{ result: PairResult; url: string }> {
  let lastError: Error = new RPCError("unreachable", "No server address was reachable");
  for (const base of link.urls) {
    let r: Response;
    try {
      r = await fetch(base + "/v1/pair", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ code: link.code, deviceName }),
        signal: AbortSignal.timeout(6000),
      });
    } catch {
      lastError = new RPCError(
        "unreachable",
        `Could not reach ${link.urls.join(" or ")}. Check that rad is running and allows this page in its web_origins.`,
      );
      continue;
    }
    if (r.status === 200) return { result: await r.json(), url: base };
    const body = await r.json().catch(() => null);
    // The server answered; trying other URLs won't help.
    if (body?.code) throw new RPCError(body.code, body.code === "unauthorized" ? "The pairing code is wrong or has expired. Run `rad pair` again." : body.message);
    lastError = new RPCError("http", `Server returned HTTP ${r.status}`);
  }
  throw lastError;
}
