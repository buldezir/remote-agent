import RAKit
import SwiftUI

/// The servers of a `pairall` link, shown in a sheet of their own.
struct PairingBundleRequest: Identifiable {
    let id = UUID()
    var links: [PairingLink]
}

/// The sheet a `pairall` link opens from outside the app.
struct PairBundleSheet: View {
    var request: PairingBundleRequest
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            PairBundleView(links: request.links) { dismiss() }
        }
        .appStyle()
    }
}

/// Pairs with several servers from one `pairall` link: a row per server
/// with a toggle, off for the ones the app has paired already (their
/// `/v1/health` gives their ids). Pairing goes through `ServerStore.pair`
/// for each chosen server at once; failures stay listed to try again.
struct PairBundleView: View {
    @Environment(ServerStore.self) private var store
    var onDone: () -> Void

    @State private var rows: [Row]
    @State private var deviceName: String
    @State private var pairing = false

    init(links: [PairingLink], deviceName: String = Platform.deviceName, onDone: @escaping () -> Void) {
        _rows = State(initialValue: links.enumerated().map { Row(id: $0.offset, link: $0.element) })
        _deviceName = State(initialValue: deviceName)
        self.onDone = onDone
    }

    struct Row: Identifiable {
        let id: Int
        let link: PairingLink
        var on = true
        var state = RowState.checking
    }

    enum RowState: Equatable {
        case checking, ready, alreadyPaired, pairing, paired
        case failed(String)
    }

    /// The servers Pair pairs.
    private var chosen: [Int] {
        rows.indices.filter { rows[$0].on && rows[$0].state != .paired }
    }

    private var checking: Bool { rows.contains { $0.state == .checking } }

    /// Every server chosen has paired.
    private var done: Bool {
        rows.contains { $0.state == .paired } && chosen.isEmpty
    }

    var body: some View {
        Form {
            Group {
                Section {
                    ForEach($rows) { $row in
                        RowView(row: $row, disabled: pairing)
                    }
                } header: {
                    Text("Servers")
                } footer: {
                    Text("The codes are valid for 10 minutes and work once.")
                }

                Section {
                    TextField("Device name", text: $deviceName)
                        .disabled(pairing)
                } header: {
                    Text("This device")
                }
            }
            .paletteRows()
        }
        .compactForm()
        .navigationTitle("Pair servers")
        .inlineTitle()
        .toolbar {
            ToolbarItem(placement: .cancellationAction) {
                if !done {
                    Button(rows.contains { $0.state == .paired } ? "Close" : "Cancel") { onDone() }
                        .disabled(pairing)
                }
            }
            ToolbarItem(placement: .confirmationAction) {
                if pairing {
                    ProgressView()
                } else if done {
                    Button("Done") { onDone() }
                } else {
                    Button(chosen.count == 1 ? "Pair 1 Server" : "Pair \(chosen.count) Servers") {
                        Task { await pair() }
                    }
                    .disabled(chosen.isEmpty || checking)
                }
            }
        }
        .interactiveDismissDisabled(pairing)
        .task { await checkPaired() }
    }

    /// Asks each server for its id, and turns off the ones paired already.
    private func checkPaired() async {
        await withTaskGroup(of: (Int, String?).self) { group in
            for row in rows where row.state == .checking {
                let link = row.link
                group.addTask { (row.id, await Pairing.serverID(link)) }
            }
            for await (i, id) in group where rows[i].state == .checking {
                if let id, store.servers.contains(where: { $0.id == id }) {
                    rows[i].state = .alreadyPaired
                    rows[i].on = false
                } else {
                    rows[i].state = .ready
                }
            }
        }
    }

    private func pair() async {
        let chosen = chosen
        guard !chosen.isEmpty, !pairing else { return }
        pairing = true
        defer { pairing = false }
        let name = deviceName
        let store = store
        for i in chosen { rows[i].state = .pairing }
        await withTaskGroup(of: (Int, String?).self) { group in
            for i in chosen {
                let link = rows[i].link
                group.addTask { (i, await Self.pair(link, deviceName: name, in: store)) }
            }
            for await (i, error) in group {
                rows[i].state = error.map { .failed($0) } ?? .paired
            }
        }
    }

    /// Pairs through the store as a single link does; the error's text, or nil.
    @MainActor private static func pair(_ link: PairingLink, deviceName: String, in store: ServerStore) async -> String? {
        do {
            try await store.pair(link, deviceName: deviceName)
            return nil
        } catch {
            return error.localizedDescription
        }
    }

    /// A base URL as host and port.
    static func address(_ url: URL) -> String {
        let host = url.host() ?? url.absoluteString
        return url.port.map { "\(host):\($0)" } ?? host
    }

    private struct RowView: View {
        @Binding var row: Row
        var disabled: Bool

        var body: some View {
            HStack(spacing: 12) {
                VStack(alignment: .leading, spacing: 2) {
                    Text(row.link.name)
                    detail
                        .scaledFont(.footnote)
                }
                Spacer(minLength: 0)
                switch row.state {
                case .pairing:
                    ProgressView()
                case .paired:
                    Image(systemName: "checkmark.circle.fill")
                        .foregroundStyle(Palette.green)
                        .accessibilityLabel("Paired")
                default:
                    Toggle(row.link.name, isOn: $row.on)
                        .labelsHidden()
                        .disabled(disabled)
                }
            }
        }

        @ViewBuilder private var detail: some View {
            switch row.state {
            case .checking:
                Text("Checking…").foregroundStyle(Palette.subtext)
            case .alreadyPaired:
                Text("Already paired").foregroundStyle(Palette.subtext)
            case .paired:
                Text("Paired").foregroundStyle(Palette.green)
            case .failed(let message):
                Text(message).foregroundStyle(Palette.red)
            case .ready, .pairing:
                Text(row.link.urls.first.map(PairBundleView.address) ?? "")
                    .foregroundStyle(Palette.subtext)
                    .lineLimit(1)
            }
        }
    }
}
