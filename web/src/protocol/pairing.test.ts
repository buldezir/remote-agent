import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { pairingLinkInHash, pairingLinkString, parsePairingBundle, parsePairingLink, parsePairingLinks, type PairingLink } from "./pairing";

describe("pairing links", () => {
  it("parses a link", () => {
    const l = parsePairingLink("remoteagent://pair?v=1&name=studio&code=abc&url=http%3A%2F%2F100.64.1.2%3A7421&url=http%3A%2F%2F127.0.0.1%3A7421");
    expect(l).toEqual({ name: "studio", code: "abc", urls: ["http://100.64.1.2:7421", "http://127.0.0.1:7421"] });
    expect(parsePairingLink("https://example.com")).toBeUndefined();
    expect(parsePairingLink("remoteagent://pair?code=abc")).toBeUndefined();
  });

  it("decodes a name with spaces", () => {
    // As written by netinfo.PairingLink for `name = "Studio Mac + iPad"`.
    const l = parsePairingLink("remoteagent://pair?code=abc&name=Studio%20Mac%20%2B%20iPad&url=http%3A%2F%2F127.0.0.1%3A7421&v=1");
    expect(l?.name).toBe("Studio Mac + iPad");
  });

  it("round-trips", () => {
    const l = { name: "Studio Mac + iPad", code: "abc", urls: ["http://127.0.0.1:7421"] };
    expect(parsePairingLink(pairingLinkString(l))).toEqual(l);
  });

  it("reads the link from a page's fragment", () => {
    // As `rad pair --web` prints it: Go's url.QueryEscape of the link.
    const link = "remoteagent://pair?code=abc&name=Studio%20Mac&url=http%3A%2F%2F127.0.0.1%3A7421&v=1";
    const hash = "#pair=" + encodeURIComponent(link);
    expect(pairingLinkInHash(hash)).toBe(link);
    expect(pairingLinkInHash("#/s/x")).toBeUndefined();
  });
});

// The vectors every client's reader of `pairall` links shares (RAKit,
// android/core, the Mac's), as fixtures.test.ts reads protocol/fixtures.
interface BundleVectors {
  encode: { servers: PairingLink[]; link: string }[];
  decode: { servers: PairingLink[]; link: string }[];
  invalid: string[];
}
const bundles: BundleVectors = JSON.parse(readFileSync(join(import.meta.dirname, "../../../protocol/vectors/pairing_bundle.json"), "utf8"));

describe("pairing bundle vectors", () => {
  it.each(bundles.decode.map((c) => [c.link, c.servers] as const))("decodes %s", (link, servers) => {
    expect(parsePairingBundle(link)).toEqual(servers);
    expect(parsePairingLinks(link)).toEqual(servers);
    expect(parsePairingLink(link)).toBeUndefined();
  });

  it.each(bundles.encode.map((c) => [c.link, c.servers] as const))("reads the Mac's link %s", (link, servers) => {
    expect(parsePairingBundle(link)).toEqual(servers);
  });

  it.each(bundles.invalid)("rejects %s", (link) => {
    expect(parsePairingBundle(link)).toBeUndefined();
    expect(parsePairingLink(link)).toBeUndefined();
    expect(parsePairingLinks(link)).toBeUndefined();
  });

  it("reads a bundle from a page's fragment", () => {
    const { link, servers } = bundles.decode[0];
    expect(parsePairingLinks(pairingLinkInHash("#pair=" + encodeURIComponent(link))!)).toEqual(servers);
  });

  it("gives a single link as a list of one", () => {
    const l = { name: "studio", code: "abc", urls: ["http://127.0.0.1:7421"] };
    expect(parsePairingLinks(pairingLinkString(l))).toEqual([l]);
    expect(parsePairingBundle(pairingLinkString(l))).toBeUndefined();
  });
});
