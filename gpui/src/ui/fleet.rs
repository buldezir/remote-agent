//! Settings › All Servers: every server at once, with this Mac as their
//! hub. Each server's rad and agents, with updates for all of them, the
//! agent new sessions start with and the system agent, set on every server,
//! the phones paired across them, and Pair a Phone (`ui::pair_phone`). It
//! drives the servers' own pages (`ServerSettingsView`), so that a task
//! started here shows there too; each page still does one server at a time.

use std::collections::{HashMap, HashSet};

use chrono::Utc;
use gpui_kit::assets::IconName as L;
use gpui_kit::component::button::{Button, ButtonVariant, ButtonVariants as _};
use gpui_kit::component::menu::{DropdownMenu as _, PopupMenuItem};
use gpui_kit::component::spinner::Spinner;
use gpui_kit::component::{Disableable as _, Icon, IconName, Sizable as _, h_flex, v_flex};
use gpui_kit::prelude::FluentBuilder as _;
use gpui_kit::{
    Anchor, AnyElement, App, ClickEvent, Context, Entity, EventEmitter, FontWeight, IntoElement, ParentElement as _,
    Render, SharedString, Styled as _, Subscription, Window, div, px,
};
use serde_json::json;

use crate::conn::{ConnState, ServerConn};
use crate::protocol::{AgentSpec, Device, DeviceList, HarnessInfo};
use crate::store::fleet::{Fit, agent_union, common, device_groups, fit, rad_updates, seen};
use crate::ui::agent_picker::{picker, row};
use crate::ui::common::{caption, plural};
use crate::ui::dialogs::{self, Choice};
use crate::ui::palette::Palette;
use crate::ui::server_settings::ServerSettingsView;
use crate::ui::session::explain;
use crate::ui::settings::{group, setting};
use crate::ui::task::Phase;

/// What All Servers asks of Settings.
pub enum FleetEvent {
    /// Show this server's own page, by its place.
    OpenServer(usize),
}

/// An agent setting: the default agent or the system agent.
#[derive(Clone, Copy, PartialEq, Eq, Hash)]
enum Field {
    Default,
    System,
}

impl Field {
    fn key(self) -> &'static str {
        match self {
            Field::Default => "default",
            Field::System => "system",
        }
    }

    fn of(self, s: &crate::protocol::ServerSettings) -> Option<AgentSpec> {
        match self {
            Field::Default => s.default_agent.clone(),
            Field::System => s.system_agent.clone(),
        }
    }

    fn none_label(self) -> &'static str {
        match self {
            Field::Default => "Last Used",
            Field::System => "None",
        }
    }
}

pub struct FleetView {
    servers: Vec<(Entity<ServerConn>, Entity<ServerSettingsView>)>,
    /// The agent chosen here before it's applied; None: the servers' own.
    drafts: HashMap<Field, Option<AgentSpec>>,
    /// What applying it did on each server that didn't take it as it was.
    applied: HashMap<Field, Vec<String>>,
    /// Each server's devices, by server id, once asked.
    devices: HashMap<String, Result<Vec<Device>, String>>,
    asking_devices: HashSet<String>,
    errors: Vec<String>,
    _subscriptions: Vec<Subscription>,
}

impl EventEmitter<FleetEvent> for FleetView {}

impl FleetView {
    pub fn new(servers: Vec<(Entity<ServerConn>, Entity<ServerSettingsView>)>, cx: &mut Context<Self>) -> Self {
        let mut subs = Vec::new();
        for (conn, view) in &servers {
            subs.push(cx.observe(view, |_, _, cx| cx.notify()));
            subs.push(cx.observe(conn, |this, conn, cx| {
                // Devices once connected, and again after a reconnect.
                let c = conn.read(cx);
                let id = c.server_id.clone();
                if c.is_connected() && !this.devices.contains_key(&id) {
                    this.load_devices(&conn, cx);
                } else if !c.is_connected() {
                    this.devices.remove(&id);
                }
                cx.notify();
            }));
        }
        let mut this = Self {
            servers,
            drafts: HashMap::new(),
            applied: HashMap::new(),
            devices: HashMap::new(),
            asking_devices: HashSet::new(),
            errors: Vec::new(),
            _subscriptions: subs,
        };
        this.reload_devices(cx);
        // A phone paired meanwhile, here or elsewhere, shows up.
        cx.spawn(async move |this, cx| {
            loop {
                cx.background_executor().timer(std::time::Duration::from_secs(10)).await;
                if this.update(cx, |this, cx| this.reload_devices(cx)).is_err() {
                    break;
                }
            }
        })
        .detach();
        this
    }

    fn connected(&self, cx: &App) -> Vec<usize> {
        (0..self.servers.len())
            .filter(|i| self.servers[*i].0.read(cx).is_connected())
            .collect()
    }

    fn name(&self, i: usize, cx: &App) -> String {
        self.servers[i].0.read(cx).name.clone()
    }

    // MARK: rad

    fn check_all(&mut self, cx: &mut Context<Self>) {
        for i in self.connected(cx) {
            self.servers[i].1.update(cx, |v, cx| v.check(true, cx));
        }
    }

    /// "Update rad on N servers?": the servers with an update, and which of
    /// them a restart would interrupt sessions on. Idle servers only is the
    /// default when some are busy.
    fn update_rad(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let updates: Vec<_> = rad_updates(self.servers.iter().enumerate().map(|(i, (_, v))| {
            let v = v.read(cx);
            let u = (!v.task_active("", cx))
                .then(|| v.update.as_ref().and_then(|u| u.as_ref().ok()))
                .flatten();
            (i, u)
        }))
        .into_iter()
        .filter(|u| self.servers[u.server].0.read(cx).is_connected())
        .collect();
        if updates.is_empty() {
            return;
        }
        let describe = |u: &crate::store::fleet::RadUpdate| {
            let name = self.name(u.server, cx);
            if u.busy.is_empty() {
                format!("{name} to {}", u.latest)
            } else {
                format!(
                    "{name} to {} (interrupts {})",
                    u.latest,
                    plural(u.busy.len(), "session", "sessions")
                )
            }
        };
        let lines: Vec<String> = updates.iter().map(describe).collect();
        let idle: Vec<usize> = updates.iter().filter(|u| u.busy.is_empty()).map(|u| u.server).collect();
        let all: Vec<usize> = updates.iter().map(|u| u.server).collect();
        let busy = all.len() - idle.len();
        let this = cx.entity().downgrade();
        let start = move |servers: Vec<usize>| {
            let this = this.clone();
            move |_: &mut Window, cx: &mut App| {
                let _ = this.update(cx, |this, cx| {
                    for i in &servers {
                        this.servers[*i].1.update(cx, |v, cx| {
                            v.start_quiet("server.update", json!({}), "Couldn't update rad".into(), cx)
                        });
                    }
                });
            }
        };
        let mut message = format!("Updates {}. rad restarts on each.", lines.join(", "));
        let mut choices = Vec::new();
        if busy > 0 {
            message += " Sessions running on a server stop when it restarts; they can go on after.";
            let label = if idle.is_empty() {
                "Update Anyway"
            } else {
                "Update All Anyway"
            };
            choices.push(Choice::new(label, ButtonVariant::Danger, start(all.clone())));
        }
        if !idle.is_empty() {
            let label = if busy > 0 {
                format!("Update {}", plural(idle.len(), "Idle Server", "Idle Servers"))
            } else {
                format!("Update {}", plural(idle.len(), "Server", "Servers"))
            };
            choices.push(Choice::new(label, ButtonVariant::Primary, start(idle)));
        }
        let title = format!("Update rad on {}?", plural(all.len(), "server", "servers"));
        dialogs::confirm(window, cx, &title, &message, choices);
    }

    // MARK: Agents

    /// The servers each agent can update on, by agent, in the order seen.
    fn agent_updates(&self, cx: &App) -> Vec<(HarnessInfo, Vec<usize>)> {
        let mut out: Vec<(HarnessInfo, Vec<usize>)> = Vec::new();
        for i in self.connected(cx) {
            let (conn, view) = &self.servers[i];
            for h in conn.read(cx).harnesses.iter().flatten() {
                if !h.installed || !h.caps.update || view.read(cx).task_active(&h.id, cx) {
                    continue;
                }
                match out.iter_mut().find(|(a, _)| a.id == h.id) {
                    Some((_, on)) => on.push(i),
                    None => out.push((h.clone(), vec![i])),
                }
            }
        }
        out
    }

    fn start_agent_updates(&mut self, jobs: Vec<(String, String, Vec<usize>)>, cx: &mut Context<Self>) {
        for (id, name, on) in jobs {
            for i in on {
                let (id, name) = (id.clone(), name.clone());
                self.servers[i].1.update(cx, |v, cx| {
                    v.start_quiet(
                        "harness.update",
                        json!({"harness": id}),
                        format!("Couldn't update {name}"),
                        cx,
                    )
                });
            }
        }
    }

    /// "Update agents on every server?": each agent's own updater, on every
    /// server it's installed on.
    fn update_all_agents(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let updates = self.agent_updates(cx);
        if updates.is_empty() {
            return;
        }
        let lines: Vec<String> = updates
            .iter()
            .map(|(h, on)| {
                let names: Vec<String> = on.iter().map(|i| self.name(*i, cx)).collect();
                format!("{} on {}", h.name, names.join(", "))
            })
            .collect();
        let jobs: Vec<(String, String, Vec<usize>)> = updates.into_iter().map(|(h, on)| (h.id, h.name, on)).collect();
        let this = cx.entity().downgrade();
        dialogs::confirm(
            window,
            cx,
            "Update every agent?",
            &format!(
                "Runs each agent's own updater: {}. rad can't tell whether there's a new version, so each one runs; sessions keep running.",
                lines.join("; ")
            ),
            vec![Choice::new("Update All", ButtonVariant::Primary, move |_, cx| {
                let jobs = jobs.clone();
                let _ = this.update(cx, |this, cx| this.start_agent_updates(jobs, cx));
            })],
        );
    }

    // MARK: Default and system agents

    /// The agent the servers have, if they all have the same one.
    fn current(&self, field: Field, cx: &App) -> Option<Option<AgentSpec>> {
        common(
            self.servers
                .iter()
                .filter_map(|(_, v)| v.read(cx).settings.as_ref().map(|s| field.of(s))),
        )
    }

    /// Sets the agent on every server that takes settings, fitting it to
    /// each one's agents.
    fn apply(&mut self, field: Field, cx: &mut Context<Self>) {
        let Some(spec) = self.drafts.get(&field).cloned() else {
            return;
        };
        let mut notes = Vec::new();
        for i in 0..self.servers.len() {
            let name = self.name(i, cx);
            let (conn, view) = self.servers[i].clone();
            let c = conn.read(cx);
            if !c.is_connected() {
                notes.push(format!("{name}: not connected, so left as it was"));
                continue;
            }
            let v = view.read(cx);
            if v.settings_unsupported {
                notes.push(format!("{name}: rad is too old to take settings"));
                continue;
            }
            if v.settings.is_none() {
                notes.push(format!("{name}: settings not loaded yet, so left as it was"));
                continue;
            }
            let harnesses = c.harnesses.clone().unwrap_or_default();
            let spec = match fit(spec.as_ref(), &harnesses, field == Field::System) {
                Fit::Exact(s) => s,
                Fit::Adjusted(s, note) => {
                    notes.push(format!("{name}: {note}"));
                    Some(s)
                }
                Fit::Skip(why) => {
                    notes.push(format!("{name}: {why}, so left as it was"));
                    continue;
                }
            };
            view.update(cx, |v, cx| v.set(field.key(), spec, cx));
        }
        self.drafts.remove(&field);
        self.applied.insert(field, notes);
        cx.notify();
    }

    fn render_agent_field(&mut self, field: Field, p: &Palette, cx: &mut Context<Self>) -> AnyElement {
        let lists: Vec<Vec<HarnessInfo>> = self
            .servers
            .iter()
            .map(|(c, _)| c.read(cx).harnesses.clone().unwrap_or_default())
            .collect();
        let agents = agent_union(lists.iter().map(|l| l.as_slice()), field == Field::System);
        let current = self.current(field, cx);
        let draft = self.drafts.get(&field).cloned();
        let shown: Option<AgentSpec> = draft.clone().or_else(|| current.clone()).flatten();
        let mixed = draft.is_none() && current.is_none();
        let ids = match field {
            Field::Default => ("fleet-default-agent", "fleet-default-model", "fleet-default-effort"),
            Field::System => ("fleet-system-agent", "fleet-system-model", "fleet-system-effort"),
        };
        let w = cx.entity().downgrade();
        let set_draft = move |spec: Option<AgentSpec>, cx: &mut App| {
            let _ = w.update(cx, |this, cx| {
                this.drafts.insert(field, spec);
                this.applied.remove(&field);
                cx.notify();
            });
        };

        let mut choices = vec![(String::new(), field.none_label().to_string())];
        choices.extend(agents.iter().map(|h| (h.id.clone(), h.name.clone())));
        let cur_id = shown.as_ref().map(|s| s.harness.clone()).unwrap_or_default();
        let label = if mixed {
            "Differs between servers".to_string()
        } else {
            choices
                .iter()
                .find(|(id, _)| *id == cur_id)
                .map(|(_, n)| n.clone())
                .unwrap_or_else(|| cur_id.clone())
        };
        let s1 = set_draft.clone();
        let mut col = v_flex().gap_2().child(row(
            "Agent",
            picker(
                ids.0,
                label,
                choices,
                if mixed { "-".into() } else { cur_id },
                move |id, _, cx| {
                    let spec = (!id.is_empty()).then_some(AgentSpec {
                        harness: id,
                        model: None,
                        effort: None,
                    });
                    s1(spec, cx)
                },
            ),
            None,
            p,
        ));
        if let Some(spec) = shown.clone()
            && let Some(h) = agents.iter().find(|h| h.id == spec.harness).cloned()
        {
            if !h.models.is_empty() {
                let mut models = vec![(String::new(), "Default".to_string())];
                models.extend(h.models.iter().map(|m| (m.id.clone(), m.name.clone())));
                let mid = spec.model.clone().unwrap_or_default();
                let label = models
                    .iter()
                    .find(|(id, _)| *id == mid)
                    .map(|(_, n)| n.clone())
                    .unwrap_or(mid.clone());
                let (s2, sp) = (set_draft.clone(), spec.clone());
                col = col.child(row(
                    "Model",
                    picker(ids.1, label, models, mid, move |id, _, cx| {
                        s2(
                            Some(AgentSpec {
                                harness: sp.harness.clone(),
                                model: (!id.is_empty()).then_some(id),
                                effort: None,
                            }),
                            cx,
                        )
                    }),
                    None,
                    p,
                ));
            }
            let efforts = h.efforts_for(spec.model.as_deref()).to_vec();
            if !efforts.is_empty() {
                let mut opts = vec![(String::new(), "Default".to_string())];
                opts.extend(efforts.iter().map(|e| (e.id.clone(), e.name.clone())));
                let eid = spec.effort.clone().unwrap_or_default();
                let label = opts
                    .iter()
                    .find(|(id, _)| *id == eid)
                    .map(|(_, n)| n.clone())
                    .unwrap_or(eid.clone());
                let (s3, sp) = (set_draft.clone(), spec.clone());
                col = col.child(row(
                    "Effort",
                    picker(ids.2, label, opts, eid, move |id, _, cx| {
                        s3(
                            Some(AgentSpec {
                                harness: sp.harness.clone(),
                                model: sp.model.clone(),
                                effort: (!id.is_empty()).then_some(id),
                            }),
                            cx,
                        )
                    }),
                    None,
                    p,
                ));
            }
        }
        let n = self.connected(cx).len();
        let changed = draft.is_some() && draft != current;
        col = col.child(
            h_flex()
                .gap_2()
                .child(
                    Button::new(SharedString::from(format!("apply-{}", field.key())))
                        .small()
                        .primary()
                        .label(format!("Set on {}", plural(n, "Server", "Servers")))
                        .disabled(!changed || n == 0)
                        .on_click(cx.listener(move |this, _: &ClickEvent, _, cx| this.apply(field, cx))),
                )
                .when(draft.is_some(), |d| {
                    d.child(
                        Button::new(SharedString::from(format!("revert-{}", field.key())))
                            .small()
                            .ghost()
                            .label("Revert")
                            .on_click(cx.listener(move |this, _: &ClickEvent, _, cx| {
                                this.drafts.remove(&field);
                                cx.notify();
                            })),
                    )
                }),
        );
        for note in self.applied.get(&field).into_iter().flatten() {
            col = col.child(div().text_xs().text_color(p.peach).child(note.clone()));
        }
        for (i, (_, v)) in self.servers.iter().enumerate() {
            if let Some(e) = v.read(cx).settings_error.get(field.key()) {
                col = col.child(
                    div()
                        .text_xs()
                        .text_color(p.red)
                        .child(format!("{}: {e}", self.name(i, cx))),
                );
            }
        }
        col.child(caption(
            match field {
                Field::Default => {
                    "Sets the agent, model and effort new sessions start with on every server. \
                     A server without that model or effort takes the agent's default; one without the agent keeps its own."
                }
                Field::System => {
                    "Sets the agent that names sessions on every server. A small, fast model is best."
                }
            },
            p,
        ))
        .into_any_element()
    }

    // MARK: Devices

    fn load_devices(&mut self, conn: &Entity<ServerConn>, cx: &mut Context<Self>) {
        let c = conn.read(cx);
        let id = c.server_id.clone();
        if !c.info.as_ref().is_some_and(|i| i.devices) || !self.asking_devices.insert(id.clone()) {
            return;
        }
        let call = c.call("device.list", json!({}));
        cx.spawn(async move |this, cx| {
            let r = call.await;
            let _ = this.update(cx, |this, cx| {
                this.asking_devices.remove(&id);
                let devices = match r.map(serde_json::from_value::<DeviceList>) {
                    Ok(Ok(l)) => Ok(l.devices),
                    Ok(Err(e)) => Err(e.to_string()),
                    Err(e) => Err(explain(&e)),
                };
                this.devices.insert(id, devices);
                cx.notify();
            });
        })
        .detach();
    }

    fn reload_devices(&mut self, cx: &mut Context<Self>) {
        for i in self.connected(cx) {
            let conn = self.servers[i].0.clone();
            self.load_devices(&conn, cx);
        }
    }

    /// Revokes a device on the servers given, by place and device id.
    fn revoke(&mut self, targets: Vec<(usize, String)>, cx: &mut Context<Self>) {
        for (i, device) in targets {
            let conn = self.servers[i].0.clone();
            let name = self.name(i, cx);
            let call = conn.read(cx).call("device.revoke", json!({"id": device}));
            cx.spawn(async move |this, cx| {
                let r = call.await;
                let _ = this.update(cx, |this, cx| {
                    if let Err(e) = r {
                        this.errors
                            .push(format!("Couldn't remove the device from {name}: {}", explain(&e)));
                    }
                    this.load_devices(&conn, cx);
                    cx.notify();
                });
            })
            .detach();
        }
    }

    fn confirm_revoke(&self, name: String, targets: Vec<(usize, String)>, window: &mut Window, cx: &mut Context<Self>) {
        let servers: Vec<String> = targets.iter().map(|(i, _)| self.name(*i, cx)).collect();
        let this = cx.entity().downgrade();
        let title = if targets.len() == 1 {
            format!("Remove “{name}” from {}?", servers[0])
        } else {
            format!("Remove “{name}” from {} servers?", targets.len())
        };
        let message = format!(
            "Its pairing with {} ends: it stops connecting within 30 seconds, and has to pair again to come back.",
            servers.join(", ")
        );
        dialogs::confirm(
            window,
            cx,
            &title,
            &message,
            vec![Choice::new("Remove", ButtonVariant::Danger, move |_, cx| {
                let targets = targets.clone();
                let _ = this.update(cx, |this, cx| this.revoke(targets, cx));
            })],
        );
    }

    fn render_devices(&mut self, p: &Palette, cx: &mut Context<Self>) -> AnyElement {
        let lists: Vec<(usize, Vec<Device>)> = (0..self.servers.len())
            .filter_map(|i| {
                let id = self.servers[i].0.read(cx).server_id.clone();
                match self.devices.get(&id) {
                    Some(Ok(d)) => Some((i, d.clone())),
                    _ => None,
                }
            })
            .collect();
        let groups = device_groups(lists.iter().map(|(i, d)| (*i, d.as_slice())));
        let now = Utc::now();
        let mut rows: Vec<AnyElement> = Vec::new();
        for (gi, g) in groups.iter().enumerate() {
            let servers: Vec<String> = g.on.iter().map(|(i, _)| self.name(*i, cx)).collect();
            let seen = seen(g.last_seen.as_deref(), now);
            let description = format!("On {} · {seen}", servers.join(", "));
            let this = cx.entity().downgrade();
            let (name, on) = (g.name.clone(), g.on.clone());
            let names = servers.clone();
            let menu = Button::new(("device-menu", gi))
                .xsmall()
                .ghost()
                .icon(IconName::Ellipsis)
                .dropdown_menu_with_anchor(Anchor::TopRight, move |mut menu, _, _| {
                    if on.len() > 1 {
                        let (w, name, all) = (
                            this.clone(),
                            name.clone(),
                            on.iter().map(|(i, d)| (*i, d.id.clone())).collect::<Vec<_>>(),
                        );
                        menu = menu
                            .item(
                                PopupMenuItem::new("Remove from All Servers…").on_click(move |_, window, cx| {
                                    let _ =
                                        w.update(cx, |v, cx| v.confirm_revoke(name.clone(), all.clone(), window, cx));
                                }),
                            )
                            .separator();
                    }
                    for ((i, d), server) in on.iter().zip(&names) {
                        let (w, name, target) = (this.clone(), name.clone(), vec![(*i, d.id.clone())]);
                        menu = menu.item(PopupMenuItem::new(format!("Remove from {server}…")).on_click(
                            move |_, window, cx| {
                                let _ =
                                    w.update(cx, |v, cx| v.confirm_revoke(name.clone(), target.clone(), window, cx));
                            },
                        ));
                    }
                    menu
                })
                .into_any_element();
            rows.push(setting(&g.name, Some(&description), menu, p));
        }
        let old: Vec<String> = self
            .servers
            .iter()
            .filter(|(c, _)| {
                let c = c.read(cx);
                c.is_connected() && !c.info.as_ref().is_some_and(|i| i.devices)
            })
            .map(|(c, _)| c.read(cx).name.clone())
            .collect();
        let loading = !self.asking_devices.is_empty();
        if rows.is_empty() {
            rows.push(
                div()
                    .px_4()
                    .py_3()
                    .child(caption(
                        if loading {
                            "Asking the servers…"
                        } else {
                            "No other device is paired with these servers."
                        },
                        p,
                    ))
                    .into_any_element(),
            );
        }
        let mut footer = "Devices by the name they paired as: a phone pairs with each server under the same one. This Mac isn't listed.".to_string();
        if !old.is_empty() {
            footer += &format!(" rad on {} is too old to list its devices.", old.join(", "));
        }
        group("Paired Devices", rows, Some(footer), p)
    }

    // MARK: Servers

    fn render_server_row(&self, i: usize, p: &Palette, cx: &mut Context<Self>) -> AnyElement {
        let (conn, view) = &self.servers[i];
        let c = conn.read(cx);
        let v = view.read(cx);
        let (dot, state) = match &c.state {
            ConnState::Connected => (p.green, None),
            ConnState::Connecting(r) => (p.yellow, Some(r.clone().unwrap_or_else(|| "Connecting…".into()))),
            ConnState::Failed(e) => (p.red, Some(e.to_string())),
        };
        let version = c.info.as_ref().map(|i| i.version.clone()).unwrap_or_else(|| "—".into());
        let rad_task = v.tasks.get("").filter(|t| t.read(cx).active());
        let rad_status: AnyElement = if let Some(t) = rad_task {
            let restarting = t.read(cx).phase == Phase::Restarting;
            h_flex()
                .gap_1()
                .child(Spinner::new().xsmall())
                .child(caption(if restarting { "Restarting…" } else { "Updating…" }, p))
                .into_any_element()
        } else {
            let text = match (&v.update, v.checking, v.update_unsupported) {
                (_, _, true) => ("update it on the computer".to_string(), p.overlay),
                (_, true, _) => ("checking…".to_string(), p.overlay),
                (Some(Ok(u)), ..) if u.available => (
                    format!("{} available", u.latest.clone().unwrap_or_default()),
                    if u.via.as_deref().is_some_and(|v| !v.is_empty()) {
                        p.accent
                    } else {
                        p.overlay
                    },
                ),
                (Some(Ok(u)), ..) if u.latest.is_some() => ("up to date".to_string(), p.green),
                (Some(Ok(u)), ..) => (u.reason.clone().unwrap_or_default(), p.overlay),
                (Some(Err(e)), ..) => (e.clone(), p.red),
                (None, ..) => (String::new(), p.overlay),
            };
            div().text_xs().text_color(text.1).child(text.0).into_any_element()
        };
        let mut agents = h_flex().gap_3().flex_wrap();
        for h in c.harnesses.iter().flatten().filter(|h| h.installed) {
            let active = v.tasks.get(&h.id).is_some_and(|t| t.read(cx).active());
            let color = if h.auth_ok { p.subtext } else { p.peach };
            agents = agents.child(
                h_flex()
                    .gap_1()
                    .child(crate::ui::badges::harness_icon(&h.id, p).xsmall())
                    .child(
                        div()
                            .text_xs()
                            .text_color(color)
                            .child(h.version.clone().unwrap_or_else(|| h.name.clone())),
                    )
                    .when(!h.auth_ok, |d| {
                        d.child(div().text_xs().text_color(p.peach).child("signed out"))
                    })
                    .when(active, |d| d.child(Spinner::new().xsmall())),
            );
        }
        let spec_label = |spec: Option<AgentSpec>, none: &str| match spec {
            None => none.to_string(),
            Some(s) => {
                let h = c.harness(&s.harness);
                let mut parts = vec![h.map(|h| h.name.clone()).unwrap_or(s.harness.clone())];
                if let Some(m) = &s.model {
                    parts.push(h.map(|h| h.model_name(m)).unwrap_or(m.clone()));
                }
                if let Some(e) = &s.effort {
                    parts.push(e.clone());
                }
                parts.join(" · ")
            }
        };
        let settings_line = v.settings.as_ref().map(|s| {
            format!(
                "New sessions: {}   ·   System agent: {}",
                spec_label(s.default_agent.clone(), "last used"),
                spec_label(s.system_agent.clone(), "none")
            )
        });
        let errors: Vec<String> = v.errors.clone();
        h_flex()
            .w_full()
            .gap_3()
            .px_4()
            .py_2p5()
            .items_start()
            .child(div().mt(px(6.)).size(px(7.)).rounded_full().flex_shrink_0().bg(dot))
            .child(
                v_flex()
                    .flex_1()
                    .min_w_0()
                    .gap_1()
                    .child(
                        h_flex()
                            .gap_2()
                            .child(
                                div()
                                    .text_sm()
                                    .font_weight(FontWeight::MEDIUM)
                                    .text_color(p.text)
                                    .child(c.name.clone()),
                            )
                            .child(
                                div()
                                    .text_xs()
                                    .font_family(crate::ui::fonts::code())
                                    .text_color(p.overlay)
                                    .child(format!("rad {version}")),
                            )
                            .child(rad_status),
                    )
                    .when_some(state, |d, s| d.child(div().text_xs().text_color(p.overlay).child(s)))
                    .when(c.is_connected(), |d| d.child(agents))
                    .when_some(settings_line, |d, l| d.child(caption(l, p)))
                    .children(errors.into_iter().map(|e| div().text_xs().text_color(p.red).child(e))),
            )
            .child(
                Button::new(("open-server", i))
                    .xsmall()
                    .ghost()
                    .label("Settings")
                    .icon(Icon::new(IconName::ChevronRight))
                    .on_click(cx.listener(move |_, _: &ClickEvent, _, cx| cx.emit(FleetEvent::OpenServer(i)))),
            )
            .into_any_element()
    }

    /// The page's groups.
    fn render_groups(&mut self, p: &Palette, cx: &mut Context<Self>) -> Vec<AnyElement> {
        let rad_n = rad_updates(self.servers.iter().enumerate().map(|(i, (c, v))| {
            let v = v.read(cx);
            let ok = c.read(cx).is_connected() && !v.task_active("", cx);
            (i, ok.then(|| v.update.as_ref().and_then(|u| u.as_ref().ok())).flatten())
        }))
        .len();
        let agent_n: usize = self.agent_updates(cx).iter().map(|(_, on)| on.len()).sum();
        let checking = self.servers.iter().any(|(_, v)| v.read(cx).checking);
        let connected = !self.connected(cx).is_empty();
        let actions = h_flex()
            .gap_2()
            .flex_wrap()
            .px_4()
            .py_2p5()
            .child(
                Button::new("fleet-update-rad")
                    .small()
                    .primary()
                    .label(if rad_n == 0 {
                        "Update rad".to_string()
                    } else {
                        format!("Update rad ({rad_n})…")
                    })
                    .disabled(rad_n == 0)
                    .on_click(cx.listener(|this, _: &ClickEvent, window, cx| this.update_rad(window, cx))),
            )
            .child(
                Button::new("fleet-update-agents")
                    .small()
                    .outline()
                    .label("Update Agents…")
                    .disabled(agent_n == 0)
                    .on_click(cx.listener(|this, _: &ClickEvent, window, cx| this.update_all_agents(window, cx))),
            )
            .child(
                Button::new("fleet-check")
                    .small()
                    .outline()
                    .label("Check for Updates")
                    .disabled(checking || !connected)
                    .on_click(cx.listener(|this, _: &ClickEvent, _, cx| this.check_all(cx))),
            )
            .child(div().flex_1())
            .child(
                Button::new("fleet-pair-phone")
                    .small()
                    .outline()
                    .icon(Icon::new(L::Smartphone))
                    .label("Pair a Phone…")
                    .disabled(!connected)
                    .on_click(cx.listener(|this, _: &ClickEvent, window, cx| {
                        let conns = this.servers.iter().map(|(c, _)| c.clone()).collect();
                        crate::ui::pair_phone::open(conns, window, cx);
                    })),
            )
            .into_any_element();
        let mut rows = vec![actions];
        rows.extend((0..self.servers.len()).map(|i| self.render_server_row(i, p, cx)));
        let servers = group(
            "Servers",
            rows,
            Some(
                "Update rad restarts it on each server, as on a server's own page; sessions running there stop. \
                 Update Agents runs each agent's own updater on every server it's on."
                    .into(),
            ),
            p,
        );
        let default = self.render_agent_field(Field::Default, p, cx);
        let system = self.render_agent_field(Field::System, p, cx);
        let card = |body: AnyElement| vec![div().px_4().py_3().child(body).into_any_element()];
        let mut out = vec![
            servers,
            group("New Sessions on Every Server", card(default), None, p),
            group("System Agent on Every Server", card(system), None, p),
            self.render_devices(p, cx),
        ];
        if !self.errors.is_empty() {
            out.push(
                v_flex()
                    .gap_1()
                    .children(
                        self.errors
                            .iter()
                            .map(|e| div().text_sm().text_color(p.red).child(e.clone())),
                    )
                    .into_any_element(),
            );
        }
        out
    }
}

impl Render for FleetView {
    fn render(&mut self, _: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let p = Palette::of(cx);
        v_flex().w_full().min_w_0().gap_6().children(self.render_groups(&p, cx))
    }
}
