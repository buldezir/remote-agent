import RAKit
import SwiftUI

/// The subtitle's picker: the agent, model and effort. Permissions stay in
/// the session menu. An empty model or effort is that agent's default.
/// Changing the agent starts from the model and effort last used with it.
struct ModelSwitchView: View {
    let connection: ServerConnection
    let store: SessionStore
    let session: Session
    @Environment(\.dismiss) private var dismiss
    @State private var harnessID: String
    @State private var model = ""
    @State private var customModel = ""
    @State private var effort = ""
    @State private var error: String?
    @State private var saving = false

    init(connection: ServerConnection, store: SessionStore, session: Session) {
        self.connection = connection
        self.store = store
        self.session = session
        _harnessID = State(initialValue: session.harness)
        let restored = Self.restore(connection.harness(session.harness), model: session.model, effort: session.effort)
        _model = State(initialValue: restored.model)
        _customModel = State(initialValue: restored.custom)
        _effort = State(initialValue: restored.effort)
    }

    var body: some View {
        NavigationStack {
            Form {
                Group {
                    Section("Agent") {
                        HarnessChoiceRows(connection: connection, harnessID: $harnessID)
                    }
                    if let harness = connection.harness(harnessID) {
                        Section("Options") {
                            options(harness)
                        }
                    }
                    if let error {
                        Section { Label(error, systemImage: "exclamationmark.triangle").foregroundStyle(Palette.red) }
                    }
                }
                .paletteRows()
            }
            .compactForm()
            .navigationTitle("Agent")
            .inlineTitle()
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Change") { Task { await apply() } }
                        .disabled(saving || connection.harness(harnessID)?.usable != true)
                }
            }
            .onChange(of: harnessID) { _, id in restoreChoices(id) }
            // Opened before the agents were listed, the pickers start at the
            // defaults: put the session's choices in once the list is here,
            // or Change would send the defaults.
            .onChange(of: connection.harness(harnessID) != nil) { _, listed in
                if listed { restoreChoices(harnessID) }
            }
            .onChange(of: model) { _, _ in keepEffort() }
            .onChange(of: customModel) { _, _ in keepEffort() }
            .task {
                if connection.harnesses == nil { await connection.refreshHarnesses() }
            }
        }
    }

    @ViewBuilder
    private func options(_ harness: HarnessInfo) -> some View {
        if let models = harness.models, !models.isEmpty {
            Picker("Model", selection: $model) {
                Text("Default").tag("")
                ForEach(models) { m in Text(m.name).tag(m.id) }
                if harness.caps.freeModel { Text("Custom…").tag("__custom") }
            }
        }
        if model == "__custom" || (harness.caps.freeModel && (harness.models ?? []).isEmpty) {
            TextField("Model id", text: $customModel)
                .plainTextInput()
        }
        let efforts = harness.efforts(forModel: harness.modelID(model, custom: customModel))
        if !efforts.isEmpty {
            Picker("Effort", selection: $effort) {
                Text("Default").tag("")
                ForEach(efforts) { e in Text(e.name).tag(e.id) }
            }
        }
    }

    /// The session's model and effort for its own agent; for another, the
    /// ones last used with it.
    private func restoreChoices(_ id: String) {
        let own = id == session.harness
        let modelID = own ? session.model : UserDefaults.standard.string(forKey: "lastModel." + id)
        let effortID = own ? session.effort : UserDefaults.standard.string(forKey: "lastEffort." + id)
        let restored = Self.restore(connection.harness(id), model: modelID, effort: effortID)
        model = restored.model
        customModel = restored.custom
        effort = restored.effort
    }

    private func keepEffort() {
        guard let harness = connection.harness(harnessID) else { return }
        let chosen = harness.modelID(model, custom: customModel)
        if !harness.efforts(forModel: chosen).contains(where: { $0.id == effort }) {
            effort = ""
        }
    }

    private func apply() async {
        guard let harness = connection.harness(harnessID), !saving else { return }
        saving = true
        error = nil
        defer { saving = false }
        let chosen = harness.modelID(model, custom: customModel) ?? ""
        do {
            _ = try await store.setModel(harness: harness.id, model: chosen, effort: effort)
            UserDefaults.standard.set(chosen, forKey: "lastModel." + harness.id)
            UserDefaults.standard.set(effort, forKey: "lastEffort." + harness.id)
            dismiss()
        } catch {
            self.error = error.localizedDescription
        }
    }

    /// The picker's model, custom id and effort for a model and effort the
    /// agent still offers; else its defaults.
    private static func restore(_ harness: HarnessInfo?, model: String?, effort: String?) -> (model: String, custom: String, effort: String) {
        guard let harness else { return ("", "", "") }
        var picked = ""
        var custom = ""
        if let model, let choice = harness.modelChoice(model) {
            (picked, custom) = choice
        }
        let chosen = harness.modelID(picked, custom: custom)
        let kept = effort.flatMap { e in harness.efforts(forModel: chosen).contains(where: { $0.id == e }) ? e : nil } ?? ""
        return (picked, custom, kept)
    }
}
