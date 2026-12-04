//! Paired servers, and pairing.
//!
//! The servers live in `servers.json` in the app's folder in
//! `~/Library/Application Support` (`identity.rs`; or `$RA_GPUI_HOME`), and
//! their tokens in the login keychain (`tokens.rs`). A file from before the Keychain held its
//! tokens itself; loading it moves them over.

use std::path::{Path, PathBuf};
use std::time::Duration;

use serde::{Deserialize, Serialize};

use crate::protocol::{PairResult, RpcError};
use crate::store::tokens::Tokens;

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "camelCase")]
pub struct SavedServer {
    pub id: String,
    pub name: String,
    /// Base URLs, the one that worked last first.
    pub urls: Vec<String>,
    pub device_id: String,
    /// In the Keychain, never in the file (an older file may have it).
    #[serde(default, skip_serializing)]
    pub token: String,
}

#[derive(Debug, Default, Serialize, Deserialize)]
struct ServersFile {
    #[serde(default)]
    servers: Vec<SavedServer>,
}

/// `$RA_GPUI_HOME`, when set.
pub fn custom_home() -> Option<String> {
    std::env::var("RA_GPUI_HOME").ok().filter(|h| !h.is_empty())
}

pub fn home_dir() -> PathBuf {
    if let Some(dir) = custom_home() {
        return PathBuf::from(dir);
    }
    let home = std::env::var_os("HOME")
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from("."));
    home.join("Library/Application Support")
        .join(crate::store::identity::current().data_folder())
}

pub struct ServerStore {
    path: PathBuf,
    tokens: Tokens,
    pub servers: Vec<SavedServer>,
}

impl ServerStore {
    pub fn load(dir: &Path, tokens: Tokens) -> Self {
        let path = dir.join("servers.json");
        let mut servers = std::fs::read(&path)
            .ok()
            .and_then(|b| serde_json::from_slice::<ServersFile>(&b).ok())
            .map(|f| f.servers)
            .unwrap_or_default();
        let mut migrated = false;
        for s in &mut servers {
            if !s.token.is_empty() {
                // An older file's token: into the Keychain, and out of the file.
                match tokens.set(&s.id, &s.token) {
                    Ok(()) => migrated = true,
                    Err(e) => eprintln!("{}: {e}", s.name),
                }
                continue;
            }
            match tokens.get(&s.id) {
                Ok(Some(token)) => s.token = token,
                // rad turns the connection away, and the sidebar says to pair again.
                Ok(None) => eprintln!("{}: no token in the Keychain", s.name),
                Err(e) => eprintln!("{}: {e}", s.name),
            }
        }
        let store = Self { path, tokens, servers };
        if migrated && let Err(e) = store.write() {
            eprintln!("servers.json: {e}");
        }
        store
    }

    /// Adds the server, or replaces the one with its id.
    pub fn save(&mut self, server: SavedServer) -> std::io::Result<()> {
        self.tokens
            .set(&server.id, &server.token)
            .map_err(std::io::Error::other)?;
        match self.servers.iter_mut().find(|s| s.id == server.id) {
            Some(s) => *s = server,
            None => self.servers.push(server),
        }
        self.write()
    }

    pub fn remove(&mut self, id: &str) -> std::io::Result<()> {
        self.tokens.delete(id);
        self.servers.retain(|s| s.id != id);
        self.write()
    }

    /// Puts the URL that worked first.
    pub fn promote(&mut self, id: &str, url: &str) -> std::io::Result<()> {
        let Some(s) = self.servers.iter_mut().find(|s| s.id == id) else {
            return Ok(());
        };
        if s.urls.first().map(String::as_str) == Some(url) {
            return Ok(());
        }
        s.urls.retain(|u| u != url);
        s.urls.insert(0, url.to_string());
        self.write()
    }

    fn write(&self) -> std::io::Result<()> {
        use std::io::Write;
        use std::os::unix::fs::OpenOptionsExt;
        if let Some(dir) = self.path.parent() {
            std::fs::create_dir_all(dir)?;
        }
        let body = serde_json::to_vec_pretty(&ServersFile {
            servers: self.servers.clone(),
        })?;
        let tmp = self.path.with_extension("json.tmp");
        let mut f = std::fs::OpenOptions::new()
            .write(true)
            .create(true)
            .truncate(true)
            .mode(0o600)
            .open(&tmp)?;
        f.write_all(&body)?;
        f.sync_all()?;
        std::fs::rename(&tmp, &self.path)
    }
}

/// A parsed `remoteagent://pair?…` link from `rad pair`.
#[derive(Debug, Clone, PartialEq)]
pub struct PairingLink {
    pub name: String,
    pub code: String,
    pub urls: Vec<String>,
}

pub fn parse_pairing_link(text: &str) -> Option<PairingLink> {
    parse_link(text).filter(|l| !l.urls.is_empty())
}

/// A pairing link whose URLs may all be gone: rad listening on every
/// interface of a Mac without Tailscale names none of them
/// (`local_pair` adds loopback's).
pub(crate) fn parse_link(text: &str) -> Option<PairingLink> {
    let query = text.trim().strip_prefix("remoteagent://pair?")?;
    let mut name = String::new();
    let mut code = String::new();
    let mut urls = Vec::new();
    for (k, v) in url::form_urlencoded::parse(query.as_bytes()) {
        match k.as_ref() {
            "name" => name = v.into_owned(),
            "code" => code = v.into_owned(),
            "url" => {
                let u = v.trim_end_matches('/').to_string();
                if is_base_url(&u) {
                    urls.push(u);
                }
            }
            _ => {}
        }
    }
    if code.is_empty() {
        return None;
    }
    if name.is_empty() {
        name = "Server".into();
    }
    Some(PairingLink { name, code, urls })
}

/// The servers a link pairs with: a `pair` link's one, or a `pairall`
/// link's every one (`parse_bundle`).
pub fn parse_pairing_links(text: &str) -> Option<Vec<PairingLink>> {
    parse_pairing_link(text).map(|l| vec![l]).or_else(|| parse_bundle(text))
}

/// A `pair` link, as `rad pair` prints it, for apps that don't read
/// `pairall` links.
pub fn pair_link(link: &PairingLink) -> String {
    let mut q = url::form_urlencoded::Serializer::new(String::new());
    q.append_pair("v", "1")
        .append_pair("name", &link.name)
        .append_pair("code", &link.code);
    for u in &link.urls {
        q.append_pair("url", u);
    }
    // Form encoding writes a space as "+", which URL parsers read as a "+".
    format!("remoteagent://pair?{}", q.finish().replace('+', "%20"))
}

/// The link that pairs a device with several servers at once:
/// `remoteagent://pairall?v=1&d=<data>`, `data` the unpadded base64url of
/// `[{"n": name, "c": code, "u": [base URL…]}]`. The Mac shows it as a QR
/// code for a phone (`ui::pair_phone`); `protocol/vectors/pairing_bundle.json`
/// holds what every client makes of it.
pub fn bundle_link(links: &[PairingLink]) -> String {
    #[derive(serde::Serialize)]
    struct Entry<'a> {
        n: &'a str,
        c: &'a str,
        u: &'a [String],
    }
    let entries: Vec<Entry> = links
        .iter()
        .map(|l| Entry {
            n: &l.name,
            c: &l.code,
            u: &l.urls,
        })
        .collect();
    let json = serde_json::to_vec(&entries).unwrap_or_default();
    format!("remoteagent://pairall?v=1&d={}", base64url_encode(&json))
}

/// A `pairall` link's servers, leaving out entries without a code or an
/// http(s) URL; none, or another version, is no link.
pub fn parse_bundle(text: &str) -> Option<Vec<PairingLink>> {
    let query = text.trim().strip_prefix("remoteagent://pairall?")?;
    let mut version = None;
    let mut data = None;
    for (k, v) in url::form_urlencoded::parse(query.as_bytes()) {
        match k.as_ref() {
            "v" => version = Some(v.into_owned()),
            "d" => data = Some(v.into_owned()),
            _ => {}
        }
    }
    if version.as_deref() != Some("1") {
        return None;
    }
    let bytes = base64url_decode(&data?)?;
    let entries: Vec<serde_json::Value> = serde_json::from_slice(&bytes).ok()?;
    let links: Vec<PairingLink> = entries
        .iter()
        .filter_map(|e| {
            let code = e.get("c")?.as_str().filter(|c| !c.is_empty())?.to_string();
            let urls: Vec<String> = e
                .get("u")?
                .as_array()?
                .iter()
                .filter_map(|u| u.as_str())
                .map(|u| u.trim_end_matches('/').to_string())
                .filter(|u| is_base_url(u))
                .collect();
            if urls.is_empty() {
                return None;
            }
            let name = e
                .get("n")
                .and_then(|n| n.as_str())
                .filter(|n| !n.is_empty())
                .unwrap_or("Server")
                .to_string();
            Some(PairingLink { name, code, urls })
        })
        .collect();
    (!links.is_empty()).then_some(links)
}

const BASE64URL: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";

fn base64url_encode(bytes: &[u8]) -> String {
    let mut out = String::with_capacity(bytes.len().div_ceil(3) * 4);
    for chunk in bytes.chunks(3) {
        let n = chunk
            .iter()
            .enumerate()
            .fold(0u32, |n, (i, b)| n | (*b as u32) << (16 - 8 * i));
        for i in 0..=chunk.len() {
            out.push(BASE64URL[(n >> (18 - 6 * i) & 63) as usize] as char);
        }
    }
    out
}

/// Base64url with or without its padding.
fn base64url_decode(text: &str) -> Option<Vec<u8>> {
    let text = text.trim_end_matches('=');
    let mut out = Vec::with_capacity(text.len() * 3 / 4);
    let (mut n, mut bits) = (0u32, 0);
    for c in text.bytes() {
        let v = BASE64URL.iter().position(|b| *b == c)? as u32;
        n = n << 6 | v;
        bits += 6;
        if bits >= 8 {
            bits -= 8;
            out.push((n >> bits) as u8);
            n &= (1 << bits) - 1;
        }
    }
    Some(out)
}

fn is_base_url(u: &str) -> bool {
    let rest = u.strip_prefix("http://").or_else(|| u.strip_prefix("https://"));
    rest.is_some_and(|r| !r.is_empty() && !r.contains('/'))
}

/// The name this client pairs as: "Remote Agent on <host>" ("Remote Agent
/// Dev on …" for the development app), without the host's domain (`.local`,
/// `.internal`, …).
pub fn device_name() -> String {
    let full = gethostname::gethostname().to_string_lossy().into_owned();
    let host = full.split('.').next().unwrap_or_default();
    crate::store::identity::current().device_name(host)
}

/// Redeems the link's code at each of its URLs in order (blocking), and
/// returns the server to save.
pub fn pair(link: &PairingLink) -> Result<SavedServer, RpcError> {
    let agent: ureq::Agent = ureq::Agent::config_builder()
        .timeout_global(Some(Duration::from_secs(6)))
        .http_status_as_error(false)
        .build()
        .into();
    let body = serde_json::json!({"code": link.code, "deviceName": device_name()});
    let mut last = RpcError::new(
        "unreachable",
        format!("rad isn't reachable at {}", link.urls.join(" or ")),
    );
    for base in &link.urls {
        let Ok(mut resp) = agent.post(&format!("{base}/v1/pair")).send_json(&body) else {
            continue;
        };
        let status = resp.status().as_u16();
        let text = resp.body_mut().read_to_string().unwrap_or_default();
        if status == 200 {
            let res: PairResult = serde_json::from_str(&text)
                .map_err(|e| RpcError::new("invalid", format!("rad's answer didn't parse: {e}")))?;
            let mut urls = vec![base.clone()];
            urls.extend(link.urls.iter().filter(|u| *u != base).cloned());
            return Ok(SavedServer {
                id: res.server_id,
                name: res.name,
                urls,
                device_id: res.device_id,
                token: res.token,
            });
        }
        // rad answered; other URLs won't do better.
        let e: Option<RpcError> = serde_json::from_str(&text).ok();
        match e {
            Some(e) if e.code == "unauthorized" => {
                return Err(RpcError::new(
                    "unauthorized",
                    "The pairing code is wrong or has expired. Run `rad pair` again.",
                ));
            }
            Some(e) if !e.code.is_empty() => return Err(e),
            _ => last = RpcError::new("http", format!("rad answered HTTP {status}")),
        }
    }
    Err(last)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[derive(serde::Deserialize)]
    struct BundleServer {
        name: String,
        code: String,
        urls: Vec<String>,
    }

    #[derive(serde::Deserialize)]
    struct BundleCase {
        link: String,
        servers: Vec<BundleServer>,
    }

    #[derive(serde::Deserialize)]
    struct BundleVectors {
        encode: Vec<BundleCase>,
        decode: Vec<BundleCase>,
        invalid: Vec<String>,
    }

    fn links(servers: &[BundleServer]) -> Vec<PairingLink> {
        servers
            .iter()
            .map(|s| PairingLink {
                name: s.name.clone(),
                code: s.code.clone(),
                urls: s.urls.clone(),
            })
            .collect()
    }

    #[test]
    fn bundle_vectors() {
        let text = std::fs::read_to_string(concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../protocol/vectors/pairing_bundle.json"
        ))
        .unwrap();
        let v: BundleVectors = serde_json::from_str(&text).unwrap();
        for c in &v.encode {
            assert_eq!(bundle_link(&links(&c.servers)), c.link);
        }
        for c in &v.decode {
            assert_eq!(parse_pairing_links(&c.link), Some(links(&c.servers)), "{}", c.link);
        }
        for link in &v.invalid {
            assert_eq!(parse_pairing_links(link), None, "{link}");
        }
    }

    #[test]
    fn makes_pair_links() {
        let link = PairingLink {
            name: "Büro box+1".into(),
            code: "abc".into(),
            urls: vec!["http://100.1.2.3:7421".into(), "http://h:1".into()],
        };
        let text = pair_link(&link);
        assert!(text.contains("name=B%C3%BCro%20box%2B1"), "{text}");
        assert_eq!(parse_pairing_link(&text), Some(link));
    }

    #[test]
    fn base64url_round_trips() {
        for len in 0..10 {
            let bytes: Vec<u8> = (0..len).map(|i| (i * 37 + 250) as u8).collect();
            assert_eq!(base64url_decode(&base64url_encode(&bytes)).unwrap(), bytes);
        }
        assert_eq!(base64url_encode(b"\xfb\xff"), "-_8");
        assert!(base64url_decode("a+b").is_none());
    }

    #[test]
    fn parses_pairing_links() {
        let link = parse_pairing_link(
            " remoteagent://pair?v=1&name=studio&code=abc&url=http%3A%2F%2F100.1.2.3%3A7421%2F&url=http://127.0.0.1:7421&url=ftp://x ",
        )
        .unwrap();
        assert_eq!(link.name, "studio");
        assert_eq!(link.code, "abc");
        assert_eq!(link.urls, ["http://100.1.2.3:7421", "http://127.0.0.1:7421"]);
        assert!(parse_pairing_link("remoteagent://pair?code=abc").is_none(), "no URLs");
        assert_eq!(
            parse_link("remoteagent://pair?code=abc").unwrap().urls,
            Vec::<String>::new()
        );
        assert!(
            parse_pairing_link("remoteagent://pair?url=http://h:1").is_none(),
            "no code"
        );
        assert!(parse_pairing_link("https://example.com/?code=a&url=http://h:1").is_none());
        assert_eq!(
            parse_pairing_link("remoteagent://pair?code=a&url=http://h:1")
                .unwrap()
                .name,
            "Server"
        );
    }

    fn scratch() -> std::path::PathBuf {
        std::env::temp_dir().join(format!("ra-gpui-test-{}", uuid::Uuid::new_v4()))
    }

    type Memory = std::rc::Rc<std::cell::RefCell<std::collections::HashMap<String, String>>>;

    #[test]
    fn keeps_servers_in_the_file_and_tokens_out_of_it() {
        use std::os::unix::fs::PermissionsExt;
        let dir = scratch();
        let memory = Memory::default();
        let mut store = ServerStore::load(&dir, Tokens::Memory(memory.clone()));
        assert!(store.servers.is_empty());
        let server = SavedServer {
            id: "srv1".into(),
            name: "studio".into(),
            urls: vec!["http://a:1".into(), "http://b:1".into()],
            device_id: "dev1".into(),
            token: "secret".into(),
        };
        store.save(server.clone()).unwrap();
        store.promote("srv1", "http://b:1").unwrap();
        let file = std::fs::read_to_string(dir.join("servers.json")).unwrap();
        assert!(!file.contains("secret"), "the token is in the file: {file}");
        assert_eq!(memory.borrow().get("srv1").map(String::as_str), Some("secret"));
        let again = ServerStore::load(&dir, Tokens::Memory(memory.clone()));
        assert_eq!(again.servers[0].urls, ["http://b:1", "http://a:1"]);
        assert_eq!(again.servers[0].token, "secret");
        let mode = std::fs::metadata(dir.join("servers.json"))
            .unwrap()
            .permissions()
            .mode();
        assert_eq!(mode & 0o777, 0o600);
        store.remove("srv1").unwrap();
        assert!(memory.borrow().is_empty());
        assert!(ServerStore::load(&dir, Tokens::Memory(memory)).servers.is_empty());
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn moves_an_older_files_tokens_into_the_keychain() {
        let dir = scratch();
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(
            dir.join("servers.json"),
            r#"{"servers":[{"id":"srv1","name":"studio","urls":["http://a:1"],"deviceId":"dev1","token":"old"}]}"#,
        )
        .unwrap();
        let memory = Memory::default();
        let store = ServerStore::load(&dir, Tokens::Memory(memory.clone()));
        assert_eq!(store.servers[0].token, "old");
        assert_eq!(memory.borrow().get("srv1").map(String::as_str), Some("old"));
        let file = std::fs::read_to_string(dir.join("servers.json")).unwrap();
        assert!(!file.contains("old"), "the token stayed in the file: {file}");
        std::fs::remove_dir_all(&dir).unwrap();
    }
}
