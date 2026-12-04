//! Pair a Phone: a QR code that pairs a phone with every server this Mac
//! is connected to, made from each one's `device.pairingLink`. All at Once
//! shows one `pairall` code (or a few, when they don't fit in one); One at
//! a Time shows each server's own `pair` code, for apps that don't read
//! `pairall` links yet. It watches each server's devices, and marks a
//! server paired when a new one shows up there.

use std::collections::{HashMap, HashSet};
use std::time::Duration;

use chrono::{DateTime, Utc};
use gpui_kit::component::WindowExt as _;
use gpui_kit::component::button::{Button, ButtonVariants as _};
use gpui_kit::component::checkbox::Checkbox;
use gpui_kit::component::spinner::Spinner;
use gpui_kit::component::{Disableable as _, Icon, IconName, Sizable as _, h_flex, v_flex};
use gpui_kit::prelude::FluentBuilder as _;
use gpui_kit::{
    AnyElement, App, AppContext as _, Bounds, ClickEvent, ClipboardItem, Context, Entity, FontWeight, IntoElement,
    ParentElement as _, Render, SharedString, Styled as _, Window, canvas, div, fill, point, px, rgb, size,
};
use qrcode::{Color, EcLevel, QrCode};
use serde_json::json;

use crate::conn::ServerConn;
use crate::protocol::{Device, DeviceList, NewPairingLink};
use crate::store::fleet::{QR_MAX, bundles, new_devices, phone_urls};
use crate::store::servers::{PairingLink, pair_link};
use crate::ui::common::caption;
use crate::ui::palette::Palette;
use crate::ui::session::explain;

pub fn open(conns: Vec<Entity<ServerConn>>, window: &mut Window, cx: &mut App) {
    let view = cx.new(|cx| PairPhoneView::new(conns, cx));
    window.open_dialog(cx, move |dialog, _, _| {
        dialog.w(px(720.)).title("Pair a Phone").child(view.clone())
    });
}

#[derive(Clone, Copy, PartialEq)]
enum Mode {
    AllAtOnce,
    OneAtATime,
}

/// A server's part in the codes.
enum Link {
    Loading,
    Ready(NewPairingLink),
    Failed(String),
}

pub struct PairPhoneView {
    conns: Vec<Entity<ServerConn>>,
    mode: Mode,
    /// The QR code shown: of the bundles in All at Once, of the servers in
    /// One at a Time.
    page: usize,
    /// The servers left out of the codes, by id.
    left_out: HashSet<String>,
    links: HashMap<String, Link>,
    /// Each server's devices as the codes were made, and the new one since.
    before: HashMap<String, Vec<Device>>,
    paired: HashMap<String, String>,
}

impl PairPhoneView {
    fn new(conns: Vec<Entity<ServerConn>>, cx: &mut Context<Self>) -> Self {
        let mut this = Self {
            conns,
            mode: Mode::AllAtOnce,
            page: 0,
            left_out: HashSet::new(),
            links: HashMap::new(),
            before: HashMap::new(),
            paired: HashMap::new(),
        };
        this.make_links(cx);
        // A tick a second for the countdown; every other one asks the
        // servers for their devices.
        cx.spawn(async move |this, cx| {
            let mut tick = 0u32;
            loop {
                cx.background_executor().timer(Duration::from_secs(1)).await;
                tick += 1;
                let alive = this.update(cx, |this, cx| {
                    if tick.is_multiple_of(2) {
                        this.watch(cx);
                    }
                    cx.notify();
                });
                if alive.is_err() {
                    break;
                }
            }
        })
        .detach();
        this
    }

    /// Whether a server can make a pairing link now, or why not.
    fn eligible(conn: &ServerConn) -> Result<(), String> {
        if !conn.is_connected() {
            return Err("Not connected".into());
        }
        match &conn.info {
            Some(i) if i.devices => Ok(()),
            Some(i) => Err(format!("rad {} can't pair from here; update it", i.version)),
            None => Err("Not connected".into()),
        }
    }

    /// New codes for every server not yet paired.
    fn make_links(&mut self, cx: &mut Context<Self>) {
        for conn in self.conns.clone() {
            let c = conn.read(cx);
            let id = c.server_id.clone();
            if self.paired.contains_key(&id) || Self::eligible(c).is_err() {
                continue;
            }
            self.links.insert(id.clone(), Link::Loading);
            let list = c.call("device.list", json!({}));
            let link = c.call("device.pairingLink", json!({}));
            cx.spawn(async move |this, cx| {
                let (list, link) = (list.await, link.await);
                let _ = this.update(cx, |this, cx| {
                    let devices = list
                        .ok()
                        .and_then(|v| serde_json::from_value::<DeviceList>(v).ok())
                        .map(|l| l.devices)
                        .unwrap_or_default();
                    this.before.insert(id.clone(), devices);
                    let link = match link.map(serde_json::from_value::<NewPairingLink>) {
                        Ok(Ok(l)) => Link::Ready(l),
                        Ok(Err(e)) => Link::Failed(e.to_string()),
                        Err(e) => Link::Failed(explain(&e)),
                    };
                    this.links.insert(id, link);
                    cx.notify();
                });
            })
            .detach();
        }
        cx.notify();
    }

    /// Asks the servers waiting for the phone for their devices.
    fn watch(&mut self, cx: &mut Context<Self>) {
        for conn in &self.conns {
            let c = conn.read(cx);
            let id = c.server_id.clone();
            if self.paired.contains_key(&id) || !matches!(self.links.get(&id), Some(Link::Ready(_))) {
                continue;
            }
            let call = c.call("device.list", json!({}));
            cx.spawn(async move |this, cx| {
                let Ok(v) = call.await else { return };
                let Ok(list) = serde_json::from_value::<DeviceList>(v) else {
                    return;
                };
                let _ = this.update(cx, |this, cx| {
                    let before = this.before.get(&id).cloned().unwrap_or_default();
                    if let Some(d) = new_devices(&before, &list.devices).first() {
                        this.paired.insert(id.clone(), d.name.clone());
                        this.advance(&id, cx);
                        cx.notify();
                    }
                });
            })
            .detach();
        }
    }

    /// One at a Time goes on to the next server once the phone paired with
    /// the one shown.
    fn advance(&mut self, paired: &str, cx: &mut Context<Self>) {
        if self.mode != Mode::OneAtATime {
            return;
        }
        let ready = self.ready(cx);
        if ready.get(self.page).map(|(id, _)| id.as_str()) == Some(paired)
            && let Some(next) = ready.iter().position(|(id, _)| !self.paired.contains_key(id))
        {
            self.page = next;
        }
    }

    /// The servers in the codes, in the sidebar's order, as the phone sees
    /// them.
    fn ready(&self, cx: &App) -> Vec<(String, PairingLink)> {
        self.conns
            .iter()
            .filter_map(|conn| {
                let c = conn.read(cx);
                if self.left_out.contains(&c.server_id) {
                    return None;
                }
                let Some(Link::Ready(l)) = self.links.get(&c.server_id) else {
                    return None;
                };
                let link = PairingLink {
                    name: l.name.clone(),
                    code: l.code.clone(),
                    urls: phone_urls(&l.urls, c.base_url.as_deref()),
                };
                Some((c.server_id.clone(), link))
            })
            .collect()
    }

    /// The codes to show, with the servers each pairs.
    fn codes(&self, cx: &App) -> Vec<(String, Vec<String>)> {
        let ready = self.ready(cx);
        match self.mode {
            Mode::OneAtATime => ready
                .iter()
                .map(|(_, l)| (pair_link(l), vec![l.name.clone()]))
                .collect(),
            Mode::AllAtOnce => {
                let waiting: Vec<PairingLink> = ready
                    .iter()
                    .filter(|(id, _)| !self.paired.contains_key(id))
                    .map(|(_, l)| l.clone())
                    .collect();
                bundles(&waiting, QR_MAX)
                    .into_iter()
                    .map(|b| {
                        let names = crate::store::servers::parse_bundle(&b)
                            .unwrap_or_default()
                            .into_iter()
                            .map(|l| l.name)
                            .collect();
                        (b, names)
                    })
                    .collect()
            }
        }
    }

    /// When the codes shown stop working: the first to expire.
    fn expires(&self) -> Option<DateTime<Utc>> {
        self.links
            .iter()
            .filter(|(id, _)| !self.paired.contains_key(*id) && !self.left_out.contains(*id))
            .filter_map(|(_, l)| match l {
                Link::Ready(l) => DateTime::parse_from_rfc3339(&l.expires_at).ok(),
                _ => None,
            })
            .map(|t| t.with_timezone(&Utc))
            .min()
    }

    fn set_mode(&mut self, mode: Mode, cx: &mut Context<Self>) {
        self.mode = mode;
        self.page = 0;
        cx.notify();
    }

    fn render_code(&mut self, p: &Palette, cx: &mut Context<Self>) -> AnyElement {
        let codes = self.codes(cx);
        let loading = self.links.values().any(|l| matches!(l, Link::Loading));
        let expires = self.expires();
        let left = expires.map(|t| (t - Utc::now()).num_seconds());
        let expired = left.is_some_and(|s| s <= 0);
        if self.page >= codes.len() {
            self.page = codes.len().saturating_sub(1);
        }
        let mut col = v_flex().w(px(300.)).flex_shrink_0().items_center().gap_3();
        let Some((text, names)) = codes.get(self.page).cloned() else {
            let all_paired = !self.paired.is_empty() && !loading;
            let message = if loading {
                "Making pairing codes…"
            } else if all_paired {
                "The phone is paired with every server here."
            } else {
                "No server here can pair a phone now."
            };
            return col
                .h(px(300.))
                .justify_center()
                .when(loading, |d| d.child(Spinner::new()))
                .when(all_paired, |d| {
                    d.child(Icon::new(IconName::CircleCheck).text_color(p.green))
                })
                .child(caption(message, p).text_center())
                .into_any_element();
        };
        col = col.child(div().relative().child(qr_code(&text, 280.)).when(expired, |d| {
            d.child(
                div()
                    .absolute()
                    .inset_0()
                    .flex()
                    .items_center()
                    .justify_center()
                    .bg(p.base.opacity(0.85))
                    .child(div().text_sm().text_color(p.text).child("Expired")),
            )
        }));
        let label = match self.mode {
            Mode::OneAtATime => names.first().cloned().unwrap_or_default(),
            Mode::AllAtOnce => names.join(", "),
        };
        col = col.child(
            div()
                .text_sm()
                .font_weight(FontWeight::MEDIUM)
                .text_color(p.text)
                .text_center()
                .child(label),
        );
        if codes.len() > 1 {
            let n = codes.len();
            col = col.child(
                h_flex()
                    .gap_2()
                    .child(
                        Button::new("prev-code")
                            .xsmall()
                            .ghost()
                            .icon(IconName::ChevronLeft)
                            .disabled(self.page == 0)
                            .on_click(cx.listener(|this, _: &ClickEvent, _, cx| {
                                this.page = this.page.saturating_sub(1);
                                cx.notify();
                            })),
                    )
                    .child(caption(format!("{} of {n}", self.page + 1), p))
                    .child(
                        Button::new("next-code")
                            .xsmall()
                            .ghost()
                            .icon(IconName::ChevronRight)
                            .disabled(self.page + 1 >= n)
                            .on_click(cx.listener(move |this, _: &ClickEvent, _, cx| {
                                this.page = (this.page + 1).min(n - 1);
                                cx.notify();
                            })),
                    ),
            );
        }
        let countdown = match left {
            Some(s) if s > 0 => format!("Expires in {}:{:02}", s / 60, s % 60),
            Some(_) => "These codes have expired.".into(),
            None => String::new(),
        };
        col.child(caption(countdown, p))
            .child(
                h_flex()
                    .gap_2()
                    .child(
                        Button::new("copy-link")
                            .small()
                            .outline()
                            .icon(IconName::Copy)
                            .label("Copy Link")
                            .on_click(move |_: &ClickEvent, _, cx| {
                                cx.write_to_clipboard(ClipboardItem::new_string(text.clone()))
                            }),
                    )
                    .child(
                        Button::new("regenerate")
                            .small()
                            .outline()
                            .label("New Codes")
                            .disabled(loading)
                            .on_click(cx.listener(|this, _: &ClickEvent, _, cx| this.make_links(cx))),
                    ),
            )
            .into_any_element()
    }

    fn render_servers(&self, p: &Palette, cx: &mut Context<Self>) -> AnyElement {
        let shown: Option<Vec<String>> = (self.mode == Mode::OneAtATime).then(|| {
            self.ready(cx)
                .get(self.page)
                .map(|(id, _)| vec![id.clone()])
                .unwrap_or_default()
        });
        let mut list = v_flex().gap_1();
        for conn in &self.conns {
            let c = conn.read(cx);
            let id = c.server_id.clone();
            let eligible = Self::eligible(c);
            let paired = self.paired.get(&id).cloned();
            let (status, color): (SharedString, _) = match (&eligible, &paired, self.links.get(&id)) {
                (_, Some(name), _) => (format!("Paired as {name}").into(), p.green),
                (Err(why), _, _) => (why.clone().into(), p.overlay),
                (_, _, Some(Link::Failed(e))) => (e.clone().into(), p.red),
                (_, _, Some(Link::Loading)) => ("Making a code…".into(), p.overlay),
                _ if self.left_out.contains(&id) => ("Left out".into(), p.overlay),
                _ => ("Waiting for the phone".into(), p.subtext),
            };
            let on_screen = shown.as_ref().is_some_and(|s| s.contains(&id));
            let checked = eligible.is_ok() && !self.left_out.contains(&id);
            let id2 = id.clone();
            list = list.child(
                h_flex()
                    .gap_2()
                    .px_2()
                    .py_1p5()
                    .rounded_md()
                    .when(on_screen, |d| d.bg(p.surface0))
                    .child(
                        Checkbox::new(SharedString::from(format!("pair-{id}")))
                            .checked(checked)
                            .disabled(eligible.is_err() || paired.is_some())
                            .small()
                            .on_click(cx.listener(move |this, on: &bool, _, cx| {
                                if *on {
                                    this.left_out.remove(&id2);
                                } else {
                                    this.left_out.insert(id2.clone());
                                }
                                cx.notify();
                            })),
                    )
                    .child(
                        v_flex()
                            .flex_1()
                            .min_w_0()
                            .child(div().text_sm().text_color(p.text).truncate().child(c.name.clone()))
                            .child(div().text_xs().text_color(color).child(status)),
                    )
                    .when(paired.is_some(), |d| {
                        d.child(Icon::new(IconName::Check).small().text_color(p.green))
                    }),
            );
        }
        list.into_any_element()
    }
}

impl Render for PairPhoneView {
    fn render(&mut self, _: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let p = Palette::of(cx);
        let mode_button = |id: &'static str, label: &'static str, mode: Mode, current: Mode, cx: &mut Context<Self>| {
            let b = Button::new(id).small().label(label);
            let b = if mode == current { b.primary() } else { b.ghost() };
            b.on_click(cx.listener(move |this, _: &ClickEvent, _, cx| this.set_mode(mode, cx)))
        };
        let help = match self.mode {
            Mode::AllAtOnce => {
                "Scan it with the Remote Agent app on your phone to pair it with every server ticked here at once. \
                 The phone leaves out the servers it has already."
            }
            Mode::OneAtATime => {
                "Each server's own code, for a phone whose app is too old to pair with several at once. \
                 The next one shows when the phone has paired."
            }
        };
        let code = self.render_code(&p, cx);
        let servers = self.render_servers(&p, cx);
        v_flex()
            .gap_4()
            .child(
                h_flex()
                    .gap_1()
                    .child(mode_button("mode-all", "All at Once", Mode::AllAtOnce, self.mode, cx))
                    .child(mode_button(
                        "mode-one",
                        "One at a Time",
                        Mode::OneAtATime,
                        self.mode,
                        cx,
                    )),
            )
            .child(caption(help, &p))
            .child(
                h_flex()
                    .items_start()
                    .gap_6()
                    .child(code)
                    .child(div().flex_1().min_w_0().child(servers)),
            )
            .child(
                h_flex().justify_end().child(
                    Button::new("done")
                        .small()
                        .primary()
                        .label("Done")
                        .on_click(|_: &ClickEvent, window, cx| window.close_dialog(cx)),
                ),
            )
    }
}

/// A QR code of `text`, `side` points square, black on white with its quiet
/// zone whatever the theme: scanners read dark on light.
fn qr_code(text: &str, side: f32) -> AnyElement {
    // More correction while it fits easily; the least for long links.
    let level = if text.len() < 400 { EcLevel::M } else { EcLevel::L };
    let Ok(code) = QrCode::with_error_correction_level(text.as_bytes(), level) else {
        return div()
            .size(px(side))
            .child("This link is too long for a QR code.")
            .into_any_element();
    };
    let width = code.width();
    let dark: Vec<bool> = code.to_colors().into_iter().map(|c| c == Color::Dark).collect();
    // Whole points per module, so that the code stays crisp.
    let quiet = 4;
    let module = (side / (width + 2 * quiet) as f32).floor().max(1.);
    let drawn = module * (width + 2 * quiet) as f32;
    canvas(
        |_, _, _| {},
        move |bounds: Bounds<gpui_kit::Pixels>, _, window, _| {
            let origin = bounds.origin + point(px((side - drawn) / 2.), px((side - drawn) / 2.));
            window.paint_quad(fill(Bounds::new(origin, size(px(drawn), px(drawn))), rgb(0xffffff)));
            for y in 0..width {
                let mut x = 0;
                while x < width {
                    if !dark[y * width + x] {
                        x += 1;
                        continue;
                    }
                    // One quad for a run of dark modules.
                    let start = x;
                    while x < width && dark[y * width + x] {
                        x += 1;
                    }
                    let at = origin + point(px((start + quiet) as f32 * module), px((y + quiet) as f32 * module));
                    window.paint_quad(fill(
                        Bounds::new(at, size(px((x - start) as f32 * module), px(module))),
                        rgb(0x000000),
                    ));
                }
            }
        },
    )
    .size(px(side))
    .into_any_element()
}
