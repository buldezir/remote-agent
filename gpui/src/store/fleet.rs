//! The Mac as the hub of every server it's paired with, free of UI: which
//! servers an update of rad reaches, how an agent chosen for all of them
//! fits each one, the phones paired across them, and the pairing links a
//! phone scans to pair with all of them at once (`ui::fleet`,
//! `ui::pair_phone`).

use crate::protocol::{AgentSpec, Choice, Device, HarnessInfo, UpdateInfo};
use crate::store::servers::{PairingLink, bundle_link};

/// A server rad's update can install on, by its place among the servers.
#[derive(Debug, Clone, PartialEq)]
pub struct RadUpdate {
    pub server: usize,
    pub latest: String,
    /// The sessions a restart would interrupt.
    pub busy: Vec<String>,
}

/// The servers with an update of rad they can install from here.
pub fn rad_updates<'a>(infos: impl IntoIterator<Item = (usize, Option<&'a UpdateInfo>)>) -> Vec<RadUpdate> {
    infos
        .into_iter()
        .filter_map(|(server, u)| {
            let u = u?;
            let installable = u.available && u.via.as_deref().is_some_and(|v| !v.is_empty());
            installable.then(|| RadUpdate {
                server,
                latest: u.latest.clone().unwrap_or_default(),
                busy: u.busy.clone(),
            })
        })
        .collect()
}

/// How an agent chosen for every server fits one of them.
#[derive(Debug, Clone, PartialEq)]
pub enum Fit {
    /// The settings take it as it is (None: Last Used, or no system agent).
    Exact(Option<AgentSpec>),
    /// The settings take it without what the server lacks, which `note` says.
    Adjusted(AgentSpec, String),
    /// The server can't take it.
    Skip(String),
}

/// Fits `spec` to a server's agents: one it lacks is skipped (and one that
/// can't be the system agent, for `system`), and a model or effort it lacks
/// gives way to the agent's default.
pub fn fit(spec: Option<&AgentSpec>, harnesses: &[HarnessInfo], system: bool) -> Fit {
    let Some(spec) = spec else { return Fit::Exact(None) };
    let Some(h) = harnesses.iter().find(|h| h.id == spec.harness && h.installed) else {
        return Fit::Skip(format!("{} isn't installed", spec.harness));
    };
    if system && !h.caps.one_shot {
        return Fit::Skip(format!("{} can't be the system agent", h.name));
    }
    let mut out = spec.clone();
    let mut notes = Vec::new();
    if let Some(m) = &spec.model
        && !h.models.is_empty()
        && !h.models.iter().any(|c| &c.id == m)
    {
        notes.push(format!("no {m}, so the default model"));
        out.model = None;
    }
    if let Some(e) = &spec.effort {
        let efforts = h.efforts_for(out.model.as_deref());
        if !efforts.is_empty() && !efforts.iter().any(|c| &c.id == e) {
            notes.push(format!("no {e} effort, so the default"));
            out.effort = None;
        }
    }
    if notes.is_empty() {
        Fit::Exact(Some(out))
    } else {
        Fit::Adjusted(out, notes.join("; "))
    }
}

/// Every server's agents as one list for a picker: each agent once, in the
/// order first seen, with the models and efforts of all its copies.
pub fn agent_union<'a>(lists: impl IntoIterator<Item = &'a [HarnessInfo]>, system: bool) -> Vec<HarnessInfo> {
    let mut out: Vec<HarnessInfo> = Vec::new();
    for h in lists.into_iter().flatten() {
        if !h.installed || (system && !h.caps.one_shot) {
            continue;
        }
        match out.iter_mut().find(|o| o.id == h.id) {
            None => out.push(h.clone()),
            Some(o) => {
                merge_choices(&mut o.models, &h.models);
                merge_choices(&mut o.efforts, &h.efforts);
            }
        }
    }
    out
}

fn merge_choices(into: &mut Vec<Choice>, from: &[Choice]) {
    for c in from {
        match into.iter_mut().find(|i| i.id == c.id) {
            None => into.push(c.clone()),
            Some(i) => merge_choices(&mut i.efforts, &c.efforts),
        }
    }
}

/// The value every server has, or None when they differ (or there are none).
pub fn common<T: PartialEq + Clone>(values: impl IntoIterator<Item = T>) -> Option<T> {
    let mut it = values.into_iter();
    let first = it.next()?;
    it.all(|v| v == first).then_some(first)
}

/// A device paired with several servers, as its name says: phones pair
/// with each server under the same name.
#[derive(Debug, Clone, PartialEq)]
pub struct DeviceGroup {
    pub name: String,
    /// The servers it's paired with, by place, with its device there.
    pub on: Vec<(usize, Device)>,
    /// The latest any server saw it.
    pub last_seen: Option<String>,
}

/// The devices paired with the servers, other than this Mac, by name, the
/// one seen last first.
pub fn device_groups<'a>(lists: impl IntoIterator<Item = (usize, &'a [Device])>) -> Vec<DeviceGroup> {
    let mut out: Vec<DeviceGroup> = Vec::new();
    for (server, devices) in lists {
        for d in devices.iter().filter(|d| !d.current) {
            let seen = d.last_seen_at.clone();
            match out.iter_mut().find(|g| g.name == d.name) {
                Some(g) => {
                    g.on.push((server, d.clone()));
                    if seen > g.last_seen {
                        g.last_seen = seen;
                    }
                }
                None => out.push(DeviceGroup {
                    name: d.name.clone(),
                    on: vec![(server, d.clone())],
                    last_seen: seen,
                }),
            }
        }
    }
    // RFC 3339 times in UTC sort as text; never seen goes last.
    out.sort_by(|a, b| b.last_seen.cmp(&a.last_seen).then_with(|| a.name.cmp(&b.name)));
    out
}

/// When a device was seen last, for its row: "seen 5m ago", "seen just
/// now", "seen Nov 3", or "never seen".
pub fn seen(last: Option<&str>, now: chrono::DateTime<chrono::Utc>) -> String {
    let age = last
        .map(|t| crate::store::sidebar::short_age_of(t, now))
        .unwrap_or_default();
    match age.as_str() {
        "" => "never seen".into(),
        "now" => "seen just now".into(),
        a if a.ends_with(|c: char| c.is_ascii_digit()) => format!("seen {a}"),
        a => format!("seen {a} ago"),
    }
}

/// The devices in `after` that `before` didn't have: a phone that just
/// paired.
pub fn new_devices<'a>(before: &[Device], after: &'a [Device]) -> Vec<&'a Device> {
    after.iter().filter(|d| !before.iter().any(|b| b.id == d.id)).collect()
}

/// The addresses a phone tries for a server: rad's own, then the one this
/// Mac reaches it at when rad didn't name it (a name in the Mac's config,
/// say), unless that's loopback, which is the phone itself.
pub fn phone_urls(rad: &[String], mac: Option<&str>) -> Vec<String> {
    let mut urls: Vec<String> = rad.iter().map(|u| u.trim_end_matches('/').to_string()).collect();
    if let Some(m) = mac.map(|m| m.trim_end_matches('/'))
        && !urls.iter().any(|u| u == m)
        && !is_loopback(m)
    {
        urls.push(m.to_string());
    }
    urls
}

fn is_loopback(url: &str) -> bool {
    let host = url
        .split_once("://")
        .map_or(url, |(_, r)| r)
        .split('/')
        .next()
        .unwrap_or_default();
    let host = host.rsplit_once(':').map_or(host, |(h, _)| h);
    host == "localhost" || host.starts_with("127.") || host == "[::1]"
}

/// The most a QR code of the links holds, in characters: a version 25 code
/// at the lowest correction, still easy to scan off a screen.
pub const QR_MAX: usize = 1200;

/// The servers' links as few `pairall` links as fit in a QR code each, in
/// their order.
pub fn bundles(links: &[PairingLink], max: usize) -> Vec<String> {
    let mut out = Vec::new();
    let mut start = 0;
    while start < links.len() {
        let mut end = start + 1;
        while end < links.len() && bundle_link(&links[start..=end]).len() <= max {
            end += 1;
        }
        out.push(bundle_link(&links[start..end]));
        start = end;
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn harness(v: serde_json::Value) -> HarnessInfo {
        serde_json::from_value(v).unwrap()
    }

    fn claude() -> HarnessInfo {
        harness(json!({
            "id": "claude", "name": "Claude Code", "installed": true, "authOk": true,
            "caps": {"oneShot": true},
            "models": [
                {"id": "opus", "name": "Opus", "efforts": [{"id": "high", "name": "High"}, {"id": "max", "name": "Max"}]},
                {"id": "haiku", "name": "Haiku"}
            ],
            "efforts": [{"id": "low", "name": "Low"}, {"id": "high", "name": "High"}]
        }))
    }

    fn spec(h: &str, m: Option<&str>, e: Option<&str>) -> AgentSpec {
        AgentSpec {
            harness: h.into(),
            model: m.map(Into::into),
            effort: e.map(Into::into),
        }
    }

    #[test]
    fn fits_an_agent_to_each_server() {
        let hs = vec![claude(), harness(json!({"id": "pi", "name": "Pi", "installed": true}))];
        assert_eq!(fit(None, &hs, false), Fit::Exact(None));
        let s = spec("claude", Some("opus"), Some("max"));
        assert_eq!(fit(Some(&s), &hs, true), Fit::Exact(Some(s.clone())));
        assert!(matches!(
            fit(Some(&spec("codex", None, None)), &hs, false),
            Fit::Skip(_)
        ));
        assert!(
            matches!(fit(Some(&spec("pi", None, None)), &hs, true), Fit::Skip(_)),
            "no oneShot"
        );
        assert_eq!(
            fit(Some(&spec("pi", None, None)), &hs, false),
            Fit::Exact(Some(spec("pi", None, None)))
        );
        match fit(Some(&spec("claude", Some("sonnet"), Some("max"))), &hs, false) {
            // No sonnet: the default model, whose efforts have no max.
            Fit::Adjusted(s, note) => {
                assert_eq!(s, spec("claude", None, None));
                assert!(note.contains("sonnet") && note.contains("max"), "{note}");
            }
            other => panic!("{other:?}"),
        }
        // Haiku has no efforts of its own: the agent's.
        assert_eq!(
            fit(Some(&spec("claude", Some("haiku"), Some("low"))), &hs, false),
            Fit::Exact(Some(spec("claude", Some("haiku"), Some("low"))))
        );
        let missing = harness(json!({"id": "claude", "name": "Claude Code", "installed": false}));
        assert!(matches!(fit(Some(&s), &[missing], false), Fit::Skip(_)));
    }

    #[test]
    fn unites_the_servers_agents() {
        let a = vec![claude()];
        let mut other = claude();
        other.models = vec![
            serde_json::from_value(json!({"id": "opus", "name": "Opus", "efforts": [{"id": "xhigh", "name": "X"}]}))
                .unwrap(),
            serde_json::from_value(json!({"id": "sonnet", "name": "Sonnet"})).unwrap(),
        ];
        let b = vec![
            other,
            harness(json!({"id": "pi", "name": "Pi", "installed": true})),
            harness(json!({"id": "codex", "name": "Codex", "installed": false})),
        ];
        let all = agent_union([a.as_slice(), b.as_slice()], false);
        assert_eq!(all.iter().map(|h| h.id.as_str()).collect::<Vec<_>>(), ["claude", "pi"]);
        let models: Vec<&str> = all[0].models.iter().map(|m| m.id.as_str()).collect();
        assert_eq!(models, ["opus", "haiku", "sonnet"]);
        let opus: Vec<&str> = all[0].models[0].efforts.iter().map(|e| e.id.as_str()).collect();
        assert_eq!(opus, ["high", "max", "xhigh"]);
        let system = agent_union([a.as_slice(), b.as_slice()], true);
        assert_eq!(system.len(), 1, "Pi can't be the system agent");
    }

    #[test]
    fn finds_rad_updates() {
        let u = |available: bool, via: Option<&str>, busy: &[&str]| UpdateInfo {
            current: "0.1.0".into(),
            latest: Some("0.2.0".into()),
            available,
            via: via.map(Into::into),
            busy: busy.iter().map(|s| s.to_string()).collect(),
            ..Default::default()
        };
        let (a, b, c, d) = (
            u(true, Some("rad"), &["Fix"]),
            u(false, Some("rad"), &[]),
            u(true, None, &[]),
            u(true, Some("app"), &[]),
        );
        let found = rad_updates([(0, Some(&a)), (1, Some(&b)), (2, Some(&c)), (3, Some(&d)), (4, None)]);
        assert_eq!(found.iter().map(|r| r.server).collect::<Vec<_>>(), [0, 3]);
        assert_eq!(found[0].busy, ["Fix"]);
        assert_eq!(found[1].latest, "0.2.0");
    }

    #[test]
    fn groups_devices_by_name() {
        let d = |id: &str, name: &str, seen: Option<&str>, current: bool| Device {
            id: id.into(),
            name: name.into(),
            last_seen_at: seen.map(Into::into),
            current,
            ..Default::default()
        };
        let a = vec![
            d("m1", "Mac", None, true),
            d("p1", "iPhone", Some("2026-12-01T10:00:00Z"), false),
        ];
        let b = vec![
            d("m2", "Mac", None, true),
            d("p2", "iPhone", Some("2026-12-03T10:00:00Z"), false),
            d("t2", "Pixel", Some("2026-12-02T10:00:00Z"), false),
            d("o2", "Old", None, false),
        ];
        let g = device_groups([(0, a.as_slice()), (1, b.as_slice())]);
        let names: Vec<&str> = g.iter().map(|g| g.name.as_str()).collect();
        assert_eq!(names, ["iPhone", "Pixel", "Old"]);
        assert_eq!(
            g[0].on.iter().map(|(s, d)| (*s, d.id.as_str())).collect::<Vec<_>>(),
            [(0, "p1"), (1, "p2")]
        );
        assert_eq!(g[0].last_seen.as_deref(), Some("2026-12-03T10:00:00Z"));
        assert_eq!(new_devices(&a, &b).len(), 4);
        assert!(new_devices(&b, &b).is_empty());
    }

    #[test]
    fn says_when_a_device_was_seen() {
        use chrono::TimeZone;
        let now = chrono::Utc.with_ymd_and_hms(2026, 12, 4, 12, 0, 0).unwrap();
        assert_eq!(seen(None, now), "never seen");
        assert_eq!(seen(Some("2026-12-04T11:59:40Z"), now), "seen just now");
        assert_eq!(seen(Some("2026-12-04T11:55:00Z"), now), "seen 5m ago");
        assert_eq!(seen(Some("2026-12-02T12:00:00Z"), now), "seen 2d ago");
        assert!(seen(Some("2026-11-03T12:00:00Z"), now).starts_with("seen Nov"));
        assert_eq!(seen(Some("garbage"), now), "never seen");
    }

    #[test]
    fn adds_the_macs_address_for_the_phone() {
        let rad = vec!["http://100.64.0.7:7421".to_string()];
        assert_eq!(phone_urls(&rad, Some("http://100.64.0.7:7421/")), rad);
        assert_eq!(
            phone_urls(&rad, Some("http://studio.tail.ts.net:7421")),
            ["http://100.64.0.7:7421", "http://studio.tail.ts.net:7421"]
        );
        assert_eq!(phone_urls(&rad, Some("http://127.0.0.1:7421")), rad);
        assert_eq!(phone_urls(&rad, Some("http://localhost:7421")), rad);
        assert_eq!(phone_urls(&rad, None), rad);
    }

    #[test]
    fn splits_links_to_fit_a_qr_code() {
        let links: Vec<PairingLink> = (0..12)
            .map(|i| PairingLink {
                name: format!("server-{i}"),
                code: format!("{i:032x}"),
                urls: vec![
                    format!("http://100.64.0.{i}:7421"),
                    format!("http://192.168.1.{i}:7421"),
                ],
            })
            .collect();
        let all = bundles(&links, QR_MAX);
        assert!(all.len() > 1);
        assert!(all.iter().all(|l| l.len() <= QR_MAX));
        let back: Vec<PairingLink> = all
            .iter()
            .flat_map(|l| crate::store::servers::parse_bundle(l).unwrap())
            .collect();
        assert_eq!(back, links);
        assert_eq!(bundles(&links[..2], QR_MAX).len(), 1);
        assert!(bundles(&[], QR_MAX).is_empty());
    }
}
