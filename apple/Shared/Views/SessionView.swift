import RAKit
import SwiftUI

struct SessionView: View {
    let connection: ServerConnection
    @Bindable var store: SessionStore
    /// The prompt takes the keyboard: the session was just started empty.
    var focusesPrompt = false
    /// An item to open the session at, from a search result: this view
    /// scrolls to it and flashes it once it's there, then lets it go. Only a
    /// request for this session counts. Nil where nothing opens sessions at
    /// an item: a `.constant(nil)` would be a new binding each time the view
    /// is made, never equal to the last, so SwiftUI would draw it again on
    /// every pass, and hiding the iPhone's tab bar would never settle.
    var focusItem: Binding<ItemFocus?>?
    /// Opens a fork of the session, as a new session opens: with whether it
    /// opened without a prompt.
    var onForked: (Session, _ empty: Bool) -> Void
    @State private var commands: [SlashCommand] = []
    /// The row of the picker that shows, command or session, that the keys
    /// are on, and whether Escape closed it for this text.
    @State private var commandIndex = 0
    @State private var commandsDismissed = false
    @State private var commandsError = false
    @State private var loadingCommands = false
    @State private var sending = false
    /// The draft is being saved, or taken back into the composer.
    @State private var savingDraft = false
    /// What goes once the user agrees to unarchive the session first.
    @State private var confirmUnarchive: ArchivedSend?
    /// The session is being unarchived, for a prompt that waits.
    @State private var unarchiving = false
    @State private var error: String?
    @State private var showDiff = false
    @State private var showModel = false
    @State private var showFork = false
    @State private var renaming: SessionRequest?
    @State private var showCommit = false
    /// The commit sheet, opened from the changes over them.
    @State private var showCommitFromDiff = false
    @State private var showTerminal = false
    @State private var terminalFocused = false
    @State private var height: CGFloat = 0
    @AppStorage(TerminalPlacement.key) private var placementSetting = TerminalPlacement.over
    @AppStorage("terminalHeight") private var terminalHeight: Double = 280
    @Environment(\.horizontalSizeClass) private var sizeClass
    @Environment(\.dismiss) private var dismiss
    @Environment(\.openMentionedSession) private var openMentionedSession
    @State private var dictation = Dictation()
    @State private var attachments = Attachments()
    @State private var scrollPosition = ScrollPosition(edge: .bottom)
    /// Whether the transcript is taller than its room, as the scroll view
    /// last laid it out.
    @State private var overflow = TranscriptOverflow()
    @FocusState private var composerFocused: Bool
    /// The find bar over the transcript, its query and the match it's on.
    @State private var findShown = false
    @State private var findQuery = ""
    @State private var findCurrent: String?
    @FocusState private var findFocused: Bool
    /// The item a search result opened at, while it flashes.
    @State private var flashing: String?
    @State private var flash = 0.0
    /// The runs of tool calls the user opened or shut, by id (`ToolRuns`).
    @State private var expandedRuns: [String: Bool] = [:]
    @AppStorage(ToolRunRow.groupKey) private var groupToolCalls = true
    /// Where the prompt's cursor goes, when it's set from here.
    @State private var promptSelection: TextSelection?
    @Environment(\.scenePhase) private var phase

    private var session: Session? { store.session ?? connection.sessions[store.sessionID] }
    /// The session was deleted, here or on another device.
    private var deleted: Bool { store.removed || (connection.indexSynced && connection.sessions[store.sessionID] == nil) }
    private var harness: HarnessInfo? { session.flatMap { connection.harness($0.harness) } }
    private var project: Project? { session.flatMap { connection.projects[$0.projectId] } }
    private var archived: Bool { session?.archived == true }
    /// The session is archived on a server that can't bring it back, where
    /// nothing can be sent. On one that can, a prompt asks to unarchive it.
    private var readOnly: Bool { archived && !connection.unarchives }

    /// The window is in front, on screen.
    private var inFront: Bool { phase == .active }

    /// The index says the session is unread while it shows here, in front: a
    /// turn ended while the window was behind, or just now, in view.
    private var unreadInView: Bool { inFront && connection.sessions[store.sessionID]?.isUnread == true }

    var body: some View {
        let matches = findMatches
        // The transcript keeps its place: in place of the messages it stays
        // underneath, hidden, and the terminal below them is the stack's
        // second child.
        VStack(spacing: 0) {
            transcript(matches)
                .imagePreviews()
                .opacity(covered ? 0 : 1)
                .allowsHitTesting(!covered)
                .accessibilityHidden(covered)
                .overlay {
                    if covered, let s = session { terminalPanel(s) }
                }
            if showTerminal, placement == .below, let s = session {
                PanelResizeHandle(height: $terminalHeight, range: 120...max(120, Double(height) - 200))
                terminalPanel(s)
                    .frame(height: min(terminalHeight, max(120, Double(height) - 200)))
            }
        }
        .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { height = $0 }
        .background { terminalShortcuts }
        .background { findShortcuts(canStep: !matches.isEmpty) }
        .onChange(of: deleted, initial: true) { _, deleted in
            // An iPhone pushed the session, so it goes back to the list. The
            // iPad's split view drops the session from its selection.
            if deleted && UIDevice.current.userInterfaceIdiom == .phone { dismiss() }
        }
        .navigationTitle(session?.title ?? "Session")
        .inlineTitle()
        .toolbar { toolbar }
        .sheet(isPresented: $showDiff) {
            NavigationStack {
                DiffView(store: store, initialTurn: nil, canRevert: session?.workspace.kind == .worktree,
                         onCommit: canCommit ? { showCommitFromDiff = true } : nil)
            }
            .sheet(isPresented: $showCommitFromDiff) {
                CommitView(connection: connection, sessionID: store.sessionID)
                    .appStyle()
            }
            .presentationSizing(.page)
            .appStyle()
        }
        .sheet(isPresented: $showCommit) {
            CommitView(connection: connection, sessionID: store.sessionID)
                .appStyle()
        }
        .sheet(isPresented: $showModel) {
            if let s = session {
                ModelSwitchView(connection: connection, store: store, session: s)
                    .appStyle()
            }
        }
        .sheet(isPresented: $showFork) {
            if let s = session {
                ForkSessionView(connection: connection, store: store, source: s, onForked: onForked)
                    .appStyle()
            }
        }
        .inspector(isPresented: terminalShown(.right)) {
            if showTerminal, placement == .right, let s = session {
                terminalPanel(s)
                    .inspectorColumnWidth(min: 320, ideal: 440, max: 900)
            }
        }
        .alert("Error", isPresented: .init(get: { error != nil }, set: { if !$0 { error = nil } })) {
            Button("OK") { error = nil }
        } message: {
            Text(error ?? "")
        }
        .renameSessionAlert($renaming)
        .alert("Unarchive session?", isPresented: .init(get: { confirmUnarchive != nil }, set: { if !$0 { confirmUnarchive = nil } }),
               presenting: confirmUnarchive) { send in
            Button("Cancel", role: .cancel) {}
            // No default action, as Rename's: iOS would draw the palette's
            // accent on the system's blue.
            Button("Unarchive and Send") { unarchiveAndSend(send) }
        } message: { _ in
            Text("This session is archived. Unarchive it to send your prompt.")
        }
        .onChange(of: dictation.error) { _, e in
            if let e { error = e; dictation.error = nil }
        }
        .onChange(of: attachments.error) { _, e in
            if let e { error = e; attachments.error = nil }
        }
        .task(id: "\(store.sessionID):\(wantsCommands)") {
            loadingCommands = false
            guard wantsCommands else { return }
            commands = []
            commandsError = false
            loadingCommands = true
            do {
                let result = try await store.commands()
                if !Task.isCancelled { commands = result }
            } catch {
                if !Task.isCancelled { commandsError = true }
            }
            if !Task.isCancelled { loadingCommands = false }
        }
        .onChange(of: store.draft) { _, _ in commandIndex = 0; commandsDismissed = false }
        .onChange(of: findQuery) { _, _ in
            // The newest match first: the transcript opens at its foot.
            findCurrent = findMatches.last
            if let id = findCurrent { scrollTo(id) }
        }
        .task(id: focusItem?.wrappedValue?.id) { await showFocusItem() }
        .onChange(of: unreadInView, initial: true) { _, unread in
            if unread { connection.markRead(store.sessionID) }
        }
        .onAppear {
            store.activate()
            if focusesPrompt { composerFocused = true }
        }
        .onDisappear {
            dictation.stop()
            store.deactivate()
        }
    }

    private func transcript(_ matches: [String]) -> some View {
        let current = currentMatch(matches)
        return ScrollView {
            TranscriptRows(connection: connection, store: store, matches: matches, current: current, findQuery: findQuery,
                           flashing: flashing, flash: flash, expandedRuns: expandedRuns, grouping: groupToolCalls,
                           draftBusy: savingDraft || unarchiving,
                           toggleRun: { id, open in expandedRuns[id] = open },
                           editDraft: editDraft,
                           sendDraft: { if archived { confirmUnarchive = .draft } else { sendDraft() } })
                // Only when what it shows changes: this view's body also runs
                // on every keystroke in the prompt.
                .equatable()
                .padding(.horizontal, Metrics.margin)
                .padding(.vertical, Metrics.gap)
                .frame(maxWidth: Metrics.readableWidth)
                .frame(maxWidth: .infinity)
                .paletteText()
        }
        // A mention's pill opens its session.
        .environment(\.mentionContext, MentionContext(connection: connection, sessionID: store.sessionID,
                                                      opener: openMentionedSession))
        .background(Palette.base)
        .scrollPosition($scrollPosition)
        .onScrollGeometryChange(for: Bool.self) { geometry in
            TranscriptFind.scrollsToItem(contentHeight: geometry.contentSize.height, visibleHeight: geometry.containerSize.height)
        } action: { _, scrolls in
            overflow.scrolls = scrolls
        }
        .defaultScrollAnchor(.bottom)
        .scrollDismissesKeyboard(.interactively)
        .safeAreaInset(edge: .top, spacing: 0) {
            if findShown {
                FindBar(query: $findQuery, count: findCount(matches, current: current), canStep: !matches.isEmpty,
                        focused: $findFocused, next: { stepFind(1) }, previous: { stepFind(-1) }, close: closeFind)
            }
        }
        .safeAreaInset(edge: .bottom) { composer }
        .acceptsImages(attachments, via: connection)
    }

    // MARK: Terminal

    /// Where the terminal shows: on an iPhone or in a narrow window always
    /// in place of the messages, otherwise where Settings says.
    private var placement: TerminalPlacement {
        if UIDevice.current.userInterfaceIdiom == .phone || sizeClass == .compact { return .over }
        return placementSetting
    }

    /// The terminal is in place of the messages.
    private var covered: Bool { showTerminal && placement == .over }

    private func terminalShown(_ p: TerminalPlacement) -> Binding<Bool> {
        Binding(get: { showTerminal && placement == p }, set: { showTerminal = $0 })
    }

    private func terminalPanel(_ s: Session) -> some View {
        TerminalPanel(connection: connection, sessionID: s.id, folder: s.workspace.path,
                      focused: $terminalFocused, hide: { showTerminal = false })
    }

    /// Return and Esc belong to the terminal while it has the keyboard.
    private var terminalHasKeys: Bool {
        showTerminal && (terminalFocused || placement == .over)
    }

    private var canOpenTerminal: Bool {
        connection.info?.terminal == true && session?.archived == false
    }

    /// The server commits, in a git project, and the session isn't archived.
    /// While the agent works, the menu item shows, but can't be chosen.
    private var canCommit: Bool {
        connection.commits && project?.isGitRepo == true && session?.archived == false
    }

    /// The server forks, and a turn ended to fork after. Archived sessions too.
    private var canFork: Bool {
        connection.info?.forks == true && session != nil && store.turns.values.contains { $0.status != .running }
    }

    /// ⌘J and ⌘` show and hide the terminal. Hiding it gives the keyboard
    /// back to the prompt.
    @ViewBuilder private var terminalShortcuts: some View {
        if canOpenTerminal {
            let title = showTerminal ? "Hide Terminal" : "Show Terminal"
            Group {
                Button(title, action: toggleTerminal).keyboardShortcut("j")
                Button(title, action: toggleTerminal).keyboardShortcut("`")
            }
            // hidden() would turn the shortcuts off.
            .opacity(0)
            .accessibilityHidden(true)
        }
    }

    private func toggleTerminal() {
        showTerminal.toggle()
        if !showTerminal { composerFocused = true }
    }

    // MARK: Find

    /// The items that hold the find bar's query, in the transcript's order.
    private var findMatches: [String] {
        findShown ? TranscriptFind.matches(store.transcript, query: findQuery) : []
    }

    /// The match the find bar is on: the one chosen, else the newest.
    private func currentMatch(_ matches: [String]) -> String? {
        if let id = findCurrent, matches.contains(id) { return id }
        return matches.last
    }

    private func findCount(_ matches: [String], current: String?) -> String? {
        if findQuery.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return nil }
        guard let current, let i = matches.firstIndex(of: current) else { return "No matches" }
        return "\(i + 1) of \(matches.count)"
    }

    private func openFind() {
        if findShown { findFocused = true } else { findShown = true }
    }

    private func closeFind() {
        // What it found stays in view.
        if let id = currentMatch(findMatches) { openRun(containing: id) }
        findShown = false
        findQuery = ""
        findCurrent = nil
        findFocused = false
    }

    /// The next match down the transcript, or with -1 the one before, round
    /// from the end to the start.
    private func stepFind(_ delta: Int) {
        let matches = findMatches
        guard let current = currentMatch(matches), let i = matches.firstIndex(of: current) else { return }
        let next = matches[(i + delta + matches.count) % matches.count]
        findCurrent = next
        scrollTo(next)
    }

    /// Scrolls an item to the middle, and again a moment later: a lazy stack
    /// places the rows it hasn't laid out yet by estimate, and the first
    /// jump can stop short. Not while the whole transcript fits, where the
    /// item shows already (`TranscriptFind.scrollsToItem`).
    private func scrollTo(_ id: String) {
        if overflow.scrolls { scrollPosition.scrollTo(id: id, anchor: .center) }
        Task {
            try? await Task.sleep(for: .milliseconds(150))
            if overflow.scrolls, id == currentMatch(findMatches) || id == flashing {
                scrollPosition.scrollTo(id: id, anchor: .center)
            }
        }
    }

    /// ⌘F opens the find bar, and ⌘G and ⇧⌘G go to the next and previous
    /// match, from a keyboard.
    private func findShortcuts(canStep: Bool) -> some View {
        Group {
            Button("Find in Session", action: openFind).keyboardShortcut("f")
            if findShown && canStep {
                Button("Find Next") { stepFind(1) }.keyboardShortcut("g")
                Button("Find Previous") { stepFind(-1) }.keyboardShortcut("g", modifiers: [.command, .shift])
            }
        }
        // hidden() would turn the shortcuts off.
        .opacity(0)
        .accessibilityHidden(true)
    }

    /// The session as the split view or the Inbox opens it.
    private var route: SessionRoute { SessionRoute(serverID: connection.server.id, sessionID: store.sessionID) }

    /// Opens the session at the item a search result asked for: once the
    /// transcript is in, the item scrolls to the middle and flashes. An item
    /// that isn't there any more leaves the transcript at its foot.
    private func showFocusItem() async {
        guard let focus = focusItem?.wrappedValue, focus.route == route else { return }
        // Once the transcript is as the server has it: a store kept from an
        // earlier visit may not have the item yet.
        while !store.isLive {
            try? await Task.sleep(for: .milliseconds(50))
            if Task.isCancelled { return }
        }
        // A sub-agent's item shows inside its tool call.
        let ids = Set(store.transcript.map(\.id))
        let target = ids.contains(focus.itemID) ? focus.itemID : store.items[focus.itemID]?.parentItemId.flatMap { ids.contains($0) ? $0 : nil }
        guard let target else {
            letGo(focus)
            return
        }
        // Once the rows are there, in its run, opened.
        openRun(containing: target)
        await Task.yield()
        flashing = target
        flash = 1
        scrollTo(target)
        try? await Task.sleep(for: .milliseconds(400))
        if Task.isCancelled { return }
        withAnimation(.easeOut(duration: 2)) { flash = 0 }
        try? await Task.sleep(for: .seconds(2))
        if Task.isCancelled { return }
        if flashing == target { flashing = nil }
        letGo(focus)
    }

    /// Done with the request, unless another came meanwhile.
    private func letGo(_ focus: ItemFocus) {
        if focusItem?.wrappedValue?.id == focus.id { focusItem?.wrappedValue = nil }
    }

    // MARK: Rows

    /// Opens the run an item is folded into, as the user would: for a search
    /// result, and what find was on as it closes.
    private func openRun(containing id: String) {
        guard groupToolCalls, let run = ToolRuns.run(containing: id, in: store.transcript, turns: store.turns),
              !(expandedRuns[run.id] ?? run.live) else { return }
        expandedRuns[run.id] = true
    }

    // MARK: Composer

    private var composer: some View {
        VStack(alignment: .leading, spacing: 4) {
            commandSuggestions
            mentionPicker
            if !attachments.isEmpty {
                AttachmentStrip(attachments: attachments, connection: connection)
            }
            HStack(alignment: .bottom, spacing: 8) {
                attachMenu
                promptField
                    .padding(.horizontal, 10)
                    .padding(.vertical, 6)
                    .background(Palette.surface0, in: RoundedRectangle(cornerRadius: Metrics.Corner.field))
                actionButtons
            }
        }
        .padding(.horizontal, Metrics.margin)
        .padding(.vertical, 6)
        .frame(maxWidth: Metrics.readableWidth)
        .frame(maxWidth: .infinity)
        .background(Palette.mantle)
        .onChange(of: composerFocused) { _, focused in
            // The keyboard has its own dictation key.
            if focused { dictation.stop() }
        }
    }

    private var wantsCommands: Bool {
        composerFocused && store.isConnected && session?.archived != true && SlashCommand.query(store.draft) != nil
    }

    private var suggestions: [SlashCommand] {
        guard composerFocused, session?.archived != true, !commandsDismissed else { return [] }
        return SlashCommand.suggestions(for: store.draft, from: commands + (harness?.commands ?? []))
    }

    /// Where the prompt's cursor is: the end of the text until the user moves
    /// it. Nil while a range is selected, which no picker completes.
    private var promptCursor: String.Index? {
        let text = store.draft
        guard let indices = promptSelection?.indices else { return text.endIndex }
        guard case .selection(let range) = indices, range.isEmpty else { return nil }
        // An index left from an earlier text stays inside this one.
        return min(range.lowerBound, text.endIndex)
    }

    /// The `@` being typed before the cursor, when the picker may show.
    private var mentionQuery: SessionMentions.Query? {
        guard composerFocused, session?.archived != true, !commandsDismissed, let cursor = promptCursor else { return nil }
        return SessionMentions.mentionQuery(store.draft, cursor: cursor)
    }

    /// The server's other sessions that match the `@` being typed.
    private var mentionSuggestions: [Session] {
        guard let q = mentionQuery else { return [] }
        // By id, so that sessions as recent as each other keep their order.
        let sessions = connection.sessions.values.sorted { $0.id < $1.id }
        return SessionMentions.mentionSuggestions(q.query, sessions: sessions, selfID: store.sessionID)
    }

    /// How many rows the picker that shows has: the commands', else the
    /// sessions'. Only one shows at a time: a command starts the prompt, and
    /// an `@` that starts a mention follows a space or starts the prompt.
    private var suggestionCount: Int {
        let commands = suggestions
        return commands.isEmpty ? mentionSuggestions.count : commands.count
    }

    /// Replaces the `@` being typed with a mention of the session, and puts
    /// the cursor after it.
    private func completeMention(_ session: Session) {
        guard let cursor = promptCursor, let q = SessionMentions.mentionQuery(store.draft, cursor: cursor) else { return }
        let (text, end) = SessionMentions.completeMention(store.draft, cursor: cursor, query: q, title: session.title, id: session.id)
        store.draft = text
        promptSelection = TextSelection(insertionPoint: end)
        composerFocused = true
    }

    /// The server's other sessions, to mention one: where the command
    /// suggestions show, while an `@` is being typed.
    @ViewBuilder private var mentionPicker: some View {
        let list = mentionSuggestions
        if let first = list.first {
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 0) {
                        ForEach(Array(list.enumerated()), id: \.element.id) { index, session in
                            Button { completeMention(session) } label: {
                                HStack(alignment: .firstTextBaseline, spacing: 8) {
                                    VStack(alignment: .leading, spacing: 2) {
                                        Text(session.title.isEmpty ? "Untitled" : session.title)
                                            .scaledFont(.footnote)
                                            .foregroundStyle(Palette.text)
                                            .lineLimit(1)
                                        if let project = connection.projects[session.projectId] {
                                            Text(project.name).scaledFont(.caption2).foregroundStyle(Palette.subtext).lineLimit(1)
                                        }
                                    }
                                    Spacer(minLength: 4)
                                    SessionAge(date: session.updatedAt)
                                        .scaledFont(.caption2)
                                        .foregroundStyle(Palette.subtext)
                                }
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .frame(minHeight: 44)
                                .padding(8)
                                .background(index == commandIndex ? Palette.surface0 : Palette.mantle)
                                .contentShape(Rectangle())
                            }
                            .buttonStyle(.plain)
                        }
                    }
                }
                .frame(maxHeight: 220)
                .onChange(of: list.map(\.id)) { _, _ in proxy.scrollTo(first.id, anchor: .top) }
                .onChange(of: commandIndex) { _, index in
                    if list.indices.contains(index) { proxy.scrollTo(list[index].id) }
                }
            }
            .background(Palette.mantle, in: RoundedRectangle(cornerRadius: Metrics.Corner.field))
            .accessibilityLabel("Session suggestions")
        }
    }

    private func completeCommand(_ command: SlashCommand) {
        store.draft = command.prompt + " "
        composerFocused = true
    }

    @ViewBuilder private var commandSuggestions: some View {
        if composerFocused, SlashCommand.query(store.draft) != nil, !commandsDismissed, session?.archived != true {
            let list = suggestions
            if let first = list.first {
                ScrollViewReader { proxy in
                    ScrollView {
                        LazyVStack(alignment: .leading, spacing: 0) {
                            // Rows are known by the command, never by their
                            // place: a lazy stack keeps a row's old command
                            // when the list it shows filters.
                            ForEach(Array(list.enumerated()), id: \.element.id) { index, command in
                                Button { completeCommand(command) } label: {
                                    HStack(alignment: .top, spacing: 8) {
                                        VStack(alignment: .leading, spacing: 2) {
                                            Text(command.prompt).scaledFont(.footnote, design: .monospaced)
                                                .foregroundStyle(Palette.text)
                                            if let description = command.description {
                                                Text(description).scaledFont(.caption2).foregroundStyle(Palette.subtext).lineLimit(2)
                                            }
                                        }
                                        Spacer(minLength: 4)
                                        if let scope = command.scope {
                                            Text(scope.capitalized).scaledFont(.caption2).foregroundStyle(Palette.subtext)
                                        }
                                    }
                                    .frame(maxWidth: .infinity, alignment: .leading)
                                    .frame(minHeight: 44)
                                    .padding(8)
                                    .background(index == commandIndex ? Palette.surface0 : Palette.mantle)
                                    .contentShape(Rectangle())
                                }
                                .buttonStyle(.plain)
                            }
                        }
                    }
                    .frame(maxHeight: 220)
                    .onChange(of: store.draft) { _, _ in proxy.scrollTo(first.id, anchor: .top) }
                    .onChange(of: list) { _, _ in proxy.scrollTo(first.id, anchor: .top) }
                    .onChange(of: commandIndex) { _, index in
                        if list.indices.contains(index) { proxy.scrollTo(list[index].id) }
                    }
                }
                .background(Palette.mantle, in: RoundedRectangle(cornerRadius: Metrics.Corner.field))
                .accessibilityLabel("Command suggestions")
            }
            if loadingCommands || commandsError {
                Text(loadingCommands ? "Loading skills…" : "Skills unavailable. Try typing / again.")
                    .scaledFont(.caption).foregroundStyle(Palette.subtext)
            }
        }
    }

    private var promptField: some View {
        TextField(text: $store.draft, selection: $promptSelection, prompt: Text(placeholder).foregroundStyle(Palette.overlay), axis: .vertical) {
            Text(placeholder)
        }
            .textFieldStyle(.plain)
            .messageFont()
            .paletteText()
            .lineLimit(1...6)
            .focused($composerFocused)
            .onKeyPress(.downArrow) {
                let count = suggestionCount
                guard count > 0 else { return .ignored }
                commandIndex = min(commandIndex + 1, count - 1)
                return .handled
            }
            .onKeyPress(.upArrow) {
                guard suggestionCount > 0 else { return .ignored }
                commandIndex = max(commandIndex - 1, 0)
                return .handled
            }
            .onKeyPress(.escape) {
                guard suggestionCount > 0 else { return .ignored }
                commandsDismissed = true
                return .handled
            }
            .onKeyPress(keys: [.tab, .return]) { press in
                guard !press.modifiers.contains(.shift) else { return .ignored }
                if suggestions.isEmpty {
                    let sessions = mentionSuggestions
                    guard sessions.indices.contains(commandIndex) else { return .ignored }
                    completeMention(sessions[commandIndex])
                    return .handled
                }
                guard suggestions.indices.contains(commandIndex) else { return .ignored }
                let selected = suggestions[commandIndex]
                if press.key == .return && store.draft == selected.prompt {
                    if mainAction == .send && canSend { mainButtonTapped() }
                } else { completeCommand(selected) }
                return .handled
            }
    }

    private var attachMenu: some View {
        AttachMenu(attachments: attachments, connection: connection)
            .disabled(readOnly)
    }

    /// Stop, while a turn runs, then save as a draft, and dictate or send.
    @ViewBuilder private var actionButtons: some View {
        if store.isRunning {
            Button {
                Task { await run { try await store.interrupt() } }
            } label: {
                Image(systemName: "stop.circle.fill").font(.system(size: Metrics.roundButton))
            }
            .buttonStyle(.borderless)
            .tint(Palette.red)
            .keyboardShortcut(".")
            .accessibilityLabel("Stop")
        }
        if offersDraft {
            Button(action: saveDraft) {
                // Smaller than the round buttons, on their middle.
                ZStack {
                    Image(systemName: "circle").font(.system(size: Metrics.roundButton)).hidden()
                    Image(systemName: "square.and.arrow.down").font(.system(size: 18))
                }
            }
            .buttonStyle(.borderless)
            .tint(Palette.subtext)
            .keyboardShortcut("s")
            .disabled(!attachments.ready || savingDraft)
            .help("Save as Draft")
            .accessibilityLabel("Save as Draft")
        }
        Button {
            mainButtonTapped()
        } label: {
            Image(systemName: mainAction.symbol)
                .font(.system(size: Metrics.roundButton))
                .contentTransition(.symbolEffect(.replace))
                .symbolEffect(.variableColor.iterative, isActive: dictation.phase == .listening)
        }
        .buttonStyle(.borderless)
        .tint(mainAction == .stopDictation ? Palette.red : Palette.accent)
        .keyboardShortcut(mainAction == .send && !terminalHasKeys ? KeyboardShortcut(.return) : nil)
        // While dictation finishes, the final pass is still rewriting the draft.
        .disabled(readOnly || unarchiving || (mainAction == .send && !canSend) || dictation.phase == .finishing)
        .help(steers ? "Queue (Return) · Steer into the turn (⇧⌘Return)" : "")
        .accessibilityLabel(mainAction.label)
        .animation(.snappy, value: mainAction)
        // ⇧⌘Return sends the prompt into the running turn, where the agent
        // takes one, from a keyboard.
        .background {
            if steers && !terminalHasKeys {
                Button("Steer") { mainButtonTapped(steer: true) }
                    .keyboardShortcut(.return, modifiers: [.command, .shift])
                    .opacity(0)
                    .frame(width: 0, height: 0)
                    .accessibilityHidden(true)
            }
        }
    }

    /// What the composer holds can join the running turn (⇧⌘Return).
    private var steers: Bool {
        mainAction == .send && canSend && store.canSteer(store.draft, harness: harness)
    }

    private enum MainAction {
        case dictate, stopDictation, send

        var symbol: String {
            switch self {
            case .dictate: "mic.circle.fill"
            case .stopDictation: "waveform.circle.fill"
            case .send: "arrow.up.circle.fill"
            }
        }

        var label: String {
            switch self {
            case .dictate: "Dictate"
            case .stopDictation: "Stop dictation"
            case .send: "Send"
            }
        }
    }

    /// The mic is the main button until the keyboard is up or there is text to
    /// send.
    private var mainAction: MainAction {
        if dictation.phase != .idle { return .stopDictation }
        return composerFocused || !nothingToSend ? .send : .dictate
    }

    private var nothingToSend: Bool {
        store.draft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty && attachments.isEmpty
    }

    /// There is something to send, and its images are on the server.
    private var canSend: Bool { !nothingToSend && attachments.ready }

    /// What the composer holds can wait in the session as its draft, to send
    /// from any device, on a server that keeps drafts, when it has none yet.
    private var offersDraft: Bool {
        connection.info?.drafts == true && session?.archived == false && session?.hasDraft == false
            && store.synced && !nothingToSend
    }

    /// With steer, a prompt joins the running turn, where the agent takes it.
    private func mainButtonTapped(steer: Bool = false) {
        switch mainAction {
        case .dictate:
            startDictation()
        case .stopDictation:
            dictation.stop()
        case .send:
            // An archived session comes back first, once the user agrees.
            if archived { confirmUnarchive = .prompt } else { send(steer: steer) }
        }
    }

    /// Sends what the composer holds.
    private func send(steer: Bool = false) {
        let text = store.draft, sent = attachments.entries
        store.draft = ""
        attachments.clear()
        scrollToFoot()
        Task {
            do {
                try await store.send(text, images: sent.compactMap(\.ref), steer: steer)
            } catch {
                // It didn't go: back into the composer, ahead of anything
                // written since.
                store.draft = [text, store.draft].filter { !$0.isEmpty }.joined(separator: "\n")
                attachments.restore(sent)
                self.error = error.localizedDescription
            }
        }
    }

    /// A prompt for an archived session: from the composer, or its draft.
    private enum ArchivedSend {
        case prompt, draft
    }

    /// Unarchives the session, then sends as a send would. If the session
    /// can't come back, the prompt stays where it was, and the error shows.
    private func unarchiveAndSend(_ what: ArchivedSend) {
        unarchiving = true
        Task {
            defer { unarchiving = false }
            do {
                try await connection.unarchive(store.sessionID)
            } catch {
                self.error = error.localizedDescription
                return
            }
            switch what {
            case .prompt: if canSend { send() }
            case .draft: sendDraft()
            }
        }
    }

    /// Saves what the composer holds as the session's draft, which then shows
    /// in the transcript in its place. It stays in the composer if that fails.
    private func saveDraft() {
        let text = store.draft, saved = attachments.entries
        savingDraft = true
        Task {
            defer { savingDraft = false }
            do {
                try await connection.saveDraft(store.sessionID, text: text, images: saved.compactMap(\.ref))
                // Whatever was written meanwhile stays.
                if store.draft == text { store.draft = "" }
                for entry in saved { attachments.remove(entry.id) }
            } catch {
                self.error = error.localizedDescription
            }
        }
    }

    /// Sends the session's draft as its prompt.
    private func sendDraft() {
        scrollToFoot()
        Task { await run { try await store.sendDraft() } }
    }

    /// Takes the draft off the server and back into the composer, ahead of
    /// anything written there since.
    private func editDraft(_ draft: Draft) {
        savingDraft = true
        Task {
            defer { savingDraft = false }
            do {
                try await connection.saveDraft(store.sessionID, text: "")
                store.draft = [draft.text, store.draft].filter { !$0.isEmpty }.joined(separator: "\n")
                attachments.restore(draft.images ?? [], via: connection)
                composerFocused = true
                // The cursor goes to the end of the text.
                await Task.yield()
                promptSelection = TextSelection(insertionPoint: store.draft.endIndex)
            } catch {
                self.error = error.localizedDescription
            }
        }
    }

    /// Back to the foot of the transcript, which then follows the reply. Not
    /// animated: in a long transcript an animated jump goes by the estimated
    /// heights of the rows it passes, which change as they're laid out, and
    /// it often stopped short of the foot, or past it in blank space.
    private func scrollToFoot() {
        scrollPosition.scrollTo(edge: .bottom)
    }

    private var placeholder: String {
        switch dictation.phase {
        case .downloading: "Downloading the speech model…"
        case .starting, .listening: "Listening…"
        case .idle, .finishing:
            if archived && connection.unarchives { "Archived. Send to unarchive" }
            else if store.isRunning { "Queue a follow-up…" }
            else { "Prompt" }
        }
    }

    /// Dictated text is appended to whatever was already typed.
    private func startDictation() {
        let prefix = store.draft
        let separator = prefix.isEmpty || prefix.last?.isWhitespace == true ? "" : " "
        let hints = [project?.name, harness?.name].compactMap { $0 }
        Task {
            await dictation.start(hints: hints) { text in store.draft = prefix + separator + text }
        }
    }

    @ToolbarContentBuilder
    private var toolbar: some ToolbarContent {
        ToolbarItem(placement: .principal) {
            VStack(spacing: 0) {
                Text(session?.title ?? "").scaledFont(.subheadline, weight: .semibold).lineLimit(1)
                if let s = session {
                    // Where the line is too narrow for the branch, it goes.
                    ViewThatFits(in: .horizontal) {
                        titleDetails(s, branch: true)
                        titleDetails(s, branch: false)
                    }
                    .scaledFont(.caption2)
                    .foregroundStyle(.secondary)
                }
            }
        }
        if let pr = session?.pullRequest {
            ToolbarItem(placement: .primaryAction) {
                PullRequestButton(pullRequest: pr)
            }
            ToolbarSpacer(.fixed, placement: .primaryAction)
        }
        ToolbarItem(placement: .primaryAction) {
            Menu {
                if let modes = harness?.modes, !modes.isEmpty {
                    Picker("Permissions", selection: Binding(
                        get: { session?.mode ?? "" },
                        set: { m in Task { await run { try await store.setMode(m) } } })) {
                        ForEach(modes) { m in Text(m.name).tag(m.id) }
                    }
                    .pickerStyle(.menu)
                }
                Button("Find in Session", systemImage: "text.magnifyingglass", action: openFind)
                if project?.isGitRepo == true {
                    Button("Changes", systemImage: "plusminus") { showDiff = true }
                }
                if canCommit {
                    Button("Commit…", systemImage: "arrow.triangle.pull") { showCommit = true }
                        .disabled(store.isRunning)
                }
                if canOpenTerminal {
                    Button(showTerminal ? "Hide Terminal" : "Terminal", systemImage: "apple.terminal") {
                        showTerminal.toggle()
                    }
                }
                if connection.renames, let s = session {
                    Button("Rename…", systemImage: "pencil") { renaming = SessionRequest(session: s, connection: connection) }
                }
                if canFork {
                    Button("Fork…", systemImage: "arrow.triangle.branch") { showFork = true }
                }
                if let s = session {
                    Section(project?.name ?? "") {
                        if canCommit {
                            // The branch opens the commit sheet, as Commit… does.
                            Button { showCommit = true } label: {
                                Label(s.workspace.branch ?? "Detached HEAD", systemImage: "arrow.triangle.branch")
                                Text("Commit…")
                            }
                            .disabled(store.isRunning)
                        } else if project?.isGitRepo == true {
                            Label(s.workspace.branch ?? "Detached HEAD", systemImage: "arrow.triangle.branch")
                        }
                        if s.workspace.kind == .worktree {
                            Label("Worktree", systemImage: "square.on.square.dashed")
                        }
                        Text(s.workspace.path)
                    }
                }
                if store.isRunning {
                    Button("Force stop agent", systemImage: "xmark.octagon", role: .destructive) {
                        Task { await run { try await store.interrupt(force: true) } }
                    }
                }
            } label: {
                Image(systemName: "ellipsis.circle")
            }
        }
    }

    /// The agent, model and effort. When the server can change them, a tap
    /// opens the picker. Permissions stay in the session menu.
    @ViewBuilder
    private func agentLine(_ s: Session) -> some View {
        let line = HStack(spacing: 4) {
            HarnessIcon(id: s.harness).imageScale(.small)
            Text(subtitle(s))
        }
        if connection.switchesModel && !s.archived {
            Button { showModel = true } label: { line }
                .buttonStyle(.plain)
                .accessibilityLabel("Change the agent, model or effort")
        } else {
            line
        }
    }

    /// The line under the title: the project and branch, then the agent.
    private func titleDetails(_ s: Session, branch: Bool) -> some View {
        HStack(spacing: 4) {
            if let place = place(s, branch: branch) {
                Text(place).fontWeight(.medium)
                Text("·")
            }
            agentLine(s)
            if let f = s.context?.fraction {
                Text("·")
                ContextGauge(fraction: f)
            }
        }
        .lineLimit(1)
    }

    /// "weather-api · main", or "weather-api · worktree ra/fix-cache": where
    /// the agent works, which nothing else shows once the sidebar is hidden.
    private func place(_ s: Session, branch: Bool = true) -> String? {
        guard let project else { return nil }
        var parts = [project.name]
        if branch {
            if s.workspace.kind == .worktree {
                parts.append(["worktree", s.workspace.branch].compactMap { $0 }.joined(separator: " "))
            } else if project.isGitRepo, let b = s.workspace.branch {
                parts.append(b)
            }
        }
        return parts.joined(separator: " · ")
    }

    /// "Opus 5.5 · high · Ask": the model (the harness until the agent reports
    /// one), its reasoning effort and the permission mode.
    private func subtitle(_ s: Session) -> String {
        [s.modelName(in: harness) ?? harness?.name ?? s.harness, s.modelInfo?.effort ?? s.effort, modeName]
            .compactMap { $0 }
            .filter { !$0.isEmpty }
            .joined(separator: " · ")
    }

    private var modeName: String? {
        guard let m = session?.mode, !m.isEmpty else { return nil }
        return harness?.modes?.first(where: { $0.id == m })?.name ?? m
    }

    private func run(_ f: () async throws -> Void) async {
        do { try await f() } catch { self.error = error.localizedDescription }
    }
}

/// The transcript's rows: the items with their runs of tool calls folded,
/// then the prompts on their way, the draft, and what the session is doing.
///
/// A view of its own, drawn again only when what it shows changes: the
/// session, its transcript, find's matches, the open runs. `SessionView`'s
/// body runs on every keystroke in the prompt, and as part of it the rows
/// were all made again each time, which in a long session took longer than
/// the keys came. Its actions are left out of the comparison: they go to
/// `SessionView`'s state, which is the same whichever body made them.
private struct TranscriptRows: View, Equatable {
    let connection: ServerConnection
    let store: SessionStore
    /// The items that hold the find bar's query, the one it is on, and the query.
    let matches: [String]
    let current: String?
    let findQuery: String
    /// The item a search result opened at, and how much of its flash is left.
    let flashing: String?
    let flash: Double
    /// The runs of tool calls the user opened or shut, by id.
    let expandedRuns: [String: Bool]
    /// Settings › Transcript › Group tool calls.
    let grouping: Bool
    /// The draft is being saved, taken back or sent.
    let draftBusy: Bool
    /// Opens or shuts a run.
    let toggleRun: (_ id: String, _ open: Bool) -> Void
    let editDraft: (Draft) -> Void
    let sendDraft: () -> Void

    nonisolated static func == (a: TranscriptRows, b: TranscriptRows) -> Bool {
        a.connection === b.connection && a.store === b.store && a.matches == b.matches && a.current == b.current
            && a.findQuery == b.findQuery && a.flashing == b.flashing && a.flash == b.flash
            && a.expandedRuns == b.expandedRuns && a.grouping == b.grouping && a.draftBusy == b.draftBusy
    }

    private var session: Session? { store.session ?? connection.sessions[store.sessionID] }
    private var harness: HarnessInfo? { session.flatMap { connection.harness($0.harness) } }
    private var archived: Bool { session?.archived == true }

    var body: some View {
        let matching = Set(matches)
        LazyVStack(alignment: .leading, spacing: Metrics.gap) {
            if !store.synced {
                ProgressView().frame(maxWidth: .infinity).padding(.top, 40)
            }
            ForEach(rows(findOn: current)) { row in
                switch row {
                case .item(let item):
                    ItemView(item: item, store: store, harness: harness)
                        .environment(\.findHighlight, matching.contains(item.id) ? findQuery : nil)
                        .background { itemTint(item.id, match: matching.contains(item.id), current: item.id == current) }
                        .id(item.id)
                case .run(let run, let expanded):
                    // Shut, it's tinted for the matches inside it.
                    let match = !expanded && run.items.contains { matching.contains($0.id) }
                    ToolRunRow(run: run, expanded: expanded) { toggleRun(run.id, !expanded) }
                        .background { itemTint(run.id, match: match, current: match && current.map(run.contains) == true) }
                        .id(run.id)
                case .turnEnd(let turn):
                    TurnFooter(turn: turn)
                }
            }
            ForEach(store.outbox.sorted(by: { $0.key < $1.key }), id: \.key) { _, out in
                UserBubble(text: out.text, images: out.images, store: store, pending: true)
            }
            if store.synced, let draft = store.unsentDraft {
                // Read-only: archived on a server that can't bring it back.
                DraftBubble(draft: draft, store: store, disabled: draftBusy || (archived && !connection.unarchives),
                            editable: !archived,
                            edit: { editDraft(draft) },
                            send: sendDraft)
            }
            if store.synced, store.transcript.isEmpty, store.outbox.isEmpty, session?.hasDraft != true {
                Text("No prompts yet. Write the first one below.")
                    .scaledFont(.footnote)
                    .foregroundStyle(.secondary)
                    .frame(maxWidth: .infinity)
                    .padding(.top, 40)
            }
            if session?.status == .running {
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text("Working…").scaledFont(.footnote).foregroundStyle(.secondary)
                }
                .padding(.leading, 4)
            }
            if let tasks = session?.backgroundTasks, !tasks.isEmpty {
                BackgroundTasksView(tasks: tasks)
            }
            if let err = session?.error, session?.status == .error {
                Label(err, systemImage: "exclamationmark.octagon")
                    .scaledFont(.footnote)
                    .foregroundStyle(Palette.red)
            }
        }
    }

    /// Items in order, runs of tool calls folded (Settings › Transcript), with
    /// a footer after the last item of each interrupted or failed turn. The
    /// run that holds the find bar's match shows open while it's on it.
    private func rows(findOn match: String?) -> [ToolRuns.Row] {
        var expanded = expandedRuns
        if let match, let run = ToolRuns.run(containing: match, in: store.transcript, turns: store.turns) {
            expanded[run.id] = true
        }
        return ToolRuns.rows(store.transcript, turns: store.turns, expanded: expanded, grouping: grouping)
    }


    /// An item's background: a tint while it holds the find bar's query, a
    /// stronger one on the match the bar is on, and a flash of the accent
    /// once a search result opened it.
    @ViewBuilder private func itemTint(_ id: String, match: Bool, current: Bool) -> some View {
        let shape = RoundedRectangle(cornerRadius: Metrics.Corner.card)
        if match || id == flashing {
            ZStack {
                if match { shape.fill(current ? FindHighlight.current : FindHighlight.match) }
                if id == flashing { shape.fill(FindHighlight.flash).opacity(flash) }
            }
            .padding(.horizontal, -6)
            .padding(.vertical, -3)
            .allowsHitTesting(false)
        }
    }
}

/// Whether the transcript is taller than the room it has in view
/// (`TranscriptFind.scrollsToItem`), as the scroll view reports it. Only
/// that, not the heights: a lazy stack reports several heights a frame as it
/// places its rows, by estimate, as a session opens, and SwiftUI logs that
/// the modifier tried to update multiple times per frame. A reference that
/// the view reads when it scrolls to an item, not state, which would draw
/// the view again each time.
private final class TranscriptOverflow {
    var scrolls = false
}

/// What the agent left running after its turn, at the foot of the
/// transcript. The agent reports back when each task ends.
struct BackgroundTasksView: View {
    let tasks: [RAKit.BackgroundTask] // not SwiftUI's

    var body: some View {
        HStack(alignment: .top, spacing: 8) {
            ProgressView().controlSize(.small)
            VStack(alignment: .leading, spacing: 4) {
                Text("Running in the background")
                ForEach(tasks) { task in
                    Label(task.description, systemImage: symbol(task.kind))
                        .lineLimit(2)
                }
            }
        }
        .scaledFont(.footnote)
        .foregroundStyle(.secondary)
        .padding(.leading, 4)
        .accessibilityElement(children: .combine)
    }

    private func symbol(_ kind: RAKit.BackgroundTask.Kind) -> String {
        switch kind {
        case .command: "terminal"
        case .agent: "person.2"
        case .other: "circle.dotted"
        }
    }
}

/// Marks a turn that did not finish normally.
struct TurnFooter: View {
    let turn: Turn

    var body: some View {
        Group {
            switch turn.status {
            case .failed: Label("Failed", systemImage: "xmark.octagon.fill").foregroundStyle(Palette.red)
            default: Label("Interrupted", systemImage: "stop.fill")
            }
        }
        .scaledFont(.caption2)
        .foregroundStyle(.secondary)
    }
}
