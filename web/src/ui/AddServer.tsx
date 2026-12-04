import { CircleCheck, CircleX, ClipboardPaste, TriangleAlert } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { parsePairingBundle, parsePairingLink, serverIdAt, type PairingLink } from "../protocol/pairing";
import type { SavedServer } from "../store/serverStore";
import { useServerStore } from "./context";
import { Modal, Spinner } from "./primitives";

/** "Browser on macOS", for the server's list of devices. */
function defaultDeviceName(): string {
  const ua = navigator.userAgent;
  const os = /iPhone|iPad/.test(ua) ? "iOS" : /Mac/.test(ua) ? "macOS" : /Android/.test(ua) ? "Android" : /Windows/.test(ua) ? "Windows" : /Linux/.test(ua) ? "Linux" : "";
  const browser = /Edg\//.test(ua) ? "Edge" : /Firefox\//.test(ua) ? "Firefox" : /Chrome\//.test(ua) ? "Chrome" : /Safari\//.test(ua) ? "Safari" : "Browser";
  return os ? `${browser} on ${os}` : browser;
}

export function AddServer({ initialLink, onClose, onPaired }: { initialLink?: string; onClose: () => void; onPaired: (s: SavedServer) => void }) {
  const store = useServerStore();
  const [linkText, setLinkText] = useState(initialLink ?? "");
  const [deviceName, setDeviceName] = useState(defaultDeviceName);
  const [pairing, setPairing] = useState(false);
  const [error, setError] = useState<string>();
  const link = parsePairingLink(linkText);
  // A `pairall` link, pasted or opened, pairs with several servers at once.
  const bundle = useMemo(() => parsePairingBundle(linkText), [linkText]);

  const pair = async () => {
    if (!link || pairing) return;
    setPairing(true);
    setError(undefined);
    try {
      const s = await store.pair(link, deviceName.trim() || defaultDeviceName());
      onClose();
      onPaired(s);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setPairing(false);
    }
  };

  if (bundle) return <PairServers links={bundle} initialDeviceName={deviceName} onClose={onClose} />;

  return (
    <Modal
      title="Pair a server"
      onClose={onClose}
      trailing={
        pairing ? (
          <Spinner />
        ) : (
          <button className="link strong" disabled={!link} onClick={pair}>
            Pair
          </button>
        )
      }
    >
      <form
        className="form"
        onSubmit={(e) => {
          e.preventDefault();
          void pair();
        }}
      >
        <h4 className="form-header">Pairing link</h4>
        <section className="form-section">
          <div className="form-row">
            <textarea
              className="link-field mono"
              rows={3}
              placeholder="remoteagent://pair?…"
              value={linkText}
              onChange={(e) => setLinkText(e.target.value)}
              autoCapitalize="off"
              autoCorrect="off"
              spellCheck={false}
              data-autofocus={initialLink ? undefined : true}
            />
            {navigator.clipboard?.readText && (
              <button
                type="button"
                className="icon-button"
                title="Paste"
                aria-label="Paste"
                onClick={async () => setLinkText(await navigator.clipboard.readText().catch(() => linkText))}
              >
                <ClipboardPaste size={18} />
              </button>
            )}
          </div>
        </section>
        <p className="form-footer">
          On the computer with rad, run <code>rad pair</code> and paste the link it prints, or open the one <code>rad pair --web {location.origin}</code> prints. The
          code is valid for 10 minutes and works once.
        </p>

        {link && (
          <>
            <h4 className="form-header">Server</h4>
            <section className="form-section">
              <div className="form-row">
                <span>Name</span>
                <span className="hint">{link.name}</span>
              </div>
              {link.urls.map((u) => (
                <div key={u} className="form-row mono small hint">
                  {u}
                </div>
              ))}
            </section>
          </>
        )}

        <h4 className="form-header">This device</h4>
        <section className="form-section">
          <label className="form-row">
            <span>Device name</span>
            <input className="text-field" value={deviceName} onChange={(e) => setDeviceName(e.target.value)} />
          </label>
        </section>

        {error && (
          <div className="form-message c-red">
            <TriangleAlert size={15} /> {error}
          </div>
        )}
        <button type="submit" hidden />
      </form>
    </Modal>
  );
}

/** A server of a `pairall` link, as the dialog shows it. */
type BundleRow =
  | { kind: "checking" }
  /** Not paired here yet, or it didn't answer `/v1/health`. */
  | { kind: "ready"; reachable: boolean }
  | { kind: "alreadyPaired" }
  | { kind: "pairing" }
  | { kind: "paired"; server: SavedServer }
  | { kind: "failed"; error: string };

/** Pairs with the servers of a `pairall` link: each one checked unless this
 *  browser has paired it already, all paired at once, each row showing how
 *  it went. */
function PairServers({ links, initialDeviceName, onClose }: { links: PairingLink[]; initialDeviceName: string; onClose: () => void }) {
  const store = useServerStore();
  const [deviceName, setDeviceName] = useState(initialDeviceName);
  const [rows, setRows] = useState<BundleRow[]>(() => links.map(() => ({ kind: "checking" })));
  const [selected, setSelected] = useState<boolean[]>(() => links.map(() => true));
  const setRow = (i: number, row: BundleRow) => setRows((rs) => rs.map((r, j) => (j === i ? row : r)));

  // Which of them this browser has paired already, by their ids.
  useEffect(() => {
    let live = true;
    links.forEach(async (l, i) => {
      const id = await serverIdAt(l.urls);
      if (!live) return;
      const known = id !== undefined && store.server(id) !== undefined;
      setRow(i, known ? { kind: "alreadyPaired" } : { kind: "ready", reachable: id !== undefined });
      if (known) setSelected((s) => s.map((x, j) => (j === i ? false : x)));
    });
    return () => {
      live = false;
    };
  }, [links, store]);

  const checking = rows.some((r) => r.kind === "checking");
  const working = rows.some((r) => r.kind === "pairing");
  const choosable = (r: BundleRow) => r.kind !== "paired" && r.kind !== "pairing" && r.kind !== "checking";
  const chosen = links.map((_, i) => i).filter((i) => selected[i] && choosable(rows[i]));
  const anyPaired = rows.some((r) => r.kind === "paired");
  // Nothing left to pair: failed ones stay checked, to try again, until unchecked.
  const finished = anyPaired && chosen.length === 0;

  const pairAll = async () => {
    if (checking || working || chosen.length === 0) return;
    const name = deviceName.trim() || defaultDeviceName();
    for (const i of chosen) setRow(i, { kind: "pairing" });
    await Promise.all(
      chosen.map(async (i) => {
        try {
          setRow(i, { kind: "paired", server: await store.pair(links[i], name) });
        } catch (e) {
          setRow(i, { kind: "failed", error: (e as Error).message });
        }
      }),
    );
  };

  const count = chosen.length;
  return (
    <Modal
      title="Pair Servers"
      onClose={onClose}
      leading={
        <button className="link" onClick={onClose}>
          {anyPaired ? "Close" : "Cancel"}
        </button>
      }
      trailing={
        working ? (
          <Spinner />
        ) : finished ? (
          <button className="link strong" onClick={onClose}>
            Done
          </button>
        ) : (
          <button className="link strong" disabled={checking || count === 0} onClick={pairAll}>
            {count === 0 ? "Pair" : `Pair ${count} ${count === 1 ? "Server" : "Servers"}`}
          </button>
        )
      }
    >
      <form
        className="form"
        onSubmit={(e) => {
          e.preventDefault();
          if (finished) onClose();
          else void pairAll();
        }}
      >
        <h4 className="form-header">Servers</h4>
        <section className="form-section">
          {links.map((l, i) => {
            const row = rows[i];
            return (
              <label key={i} className="form-row pair-server" data-testid="pair-server">
                <input
                  type="checkbox"
                  className="switch"
                  checked={row.kind === "paired" || (selected[i] && choosable(row))}
                  disabled={!choosable(row) || working}
                  onChange={(e) => setSelected((s) => s.map((x, j) => (j === i ? e.target.checked : x)))}
                />
                <span className="pair-server-text">
                  <span>{l.name}</span>
                  <BundleRowDetail link={l} row={row} />
                </span>
                <BundleRowIcon row={row} />
              </label>
            );
          })}
        </section>
        <p className="form-footer">
          These servers' codes are valid for 10 minutes and work once. A server this browser has paired with already is left out; check it to pair again.
        </p>

        <h4 className="form-header">This device</h4>
        <section className="form-section">
          <label className="form-row">
            <span>Device name</span>
            <input className="text-field" value={deviceName} disabled={working} onChange={(e) => setDeviceName(e.target.value)} />
          </label>
        </section>
        <button type="submit" hidden />
      </form>
    </Modal>
  );
}

function BundleRowDetail({ link, row }: { link: PairingLink; row: BundleRow }) {
  switch (row.kind) {
    case "alreadyPaired":
      return <span className="small hint">Already paired</span>;
    case "pairing":
      return <span className="small hint">Pairing…</span>;
    case "paired":
      return <span className="small hint">Paired</span>;
    case "failed":
      return <span className="small c-red">{row.error}</span>;
    case "ready":
      if (!row.reachable) return <span className="small hint">Didn't answer at {link.urls.join(" or ")}</span>;
      break;
  }
  return <span className="small hint mono">{link.urls[0]}</span>;
}

function BundleRowIcon({ row }: { row: BundleRow }) {
  switch (row.kind) {
    case "checking":
    case "pairing":
      return <Spinner size={17} />;
    case "paired":
      return <CircleCheck size={17} className="c-green" aria-label="Paired" />;
    case "failed":
      return <CircleX size={17} className="c-red" aria-label="Failed" />;
    default:
      return null;
  }
}
