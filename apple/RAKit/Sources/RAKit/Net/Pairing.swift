import Foundation

extension PairingLink {
    /// Parses a `remoteagent://pair?...` link from `rad pair`.
    public init?(string: String) {
        guard let comps = URLComponents(string: string.trimmingCharacters(in: .whitespacesAndNewlines)),
              comps.scheme == "remoteagent", comps.host == "pair" else { return nil }
        let items = comps.queryItems ?? []
        guard let code = items.first(where: { $0.name == "code" })?.value, !code.isEmpty else { return nil }
        let name = items.first(where: { $0.name == "name" })?.value ?? "Server"
        let urls = items.filter { $0.name == "url" }.compactMap { $0.value.flatMap(URL.init(string:)) }
        if urls.isEmpty { return nil }
        self.init(name: name, code: code, urls: urls)
    }
}

/// A link that pairs with several servers at once, as the Mac client shows
/// it: `remoteagent://pairall?v=1&d=<data>`, where `data` is the base64url
/// encoding (padded or not) of UTF-8 JSON, an array `[{"n": name, "c": code,
/// "u": [base URL…]}]`. protocol/vectors/pairing_bundle.json has the cases.
public enum PairingBundle {
    /// The link's servers, or nil when it isn't a `pairall` link of version 1
    /// with at least one usable entry. Entries that aren't objects, or
    /// without a code (non-empty text) or a usable base URL, are left out; a
    /// name that's missing, empty or not text is "Server".
    public static func parse(_ string: String) -> [PairingLink]? {
        guard let comps = URLComponents(string: string.trimmingCharacters(in: .whitespacesAndNewlines)),
              comps.scheme == "remoteagent", comps.host == "pairall" else { return nil }
        let items = comps.queryItems ?? []
        guard items.first(where: { $0.name == "v" })?.value == "1",
              let d = items.first(where: { $0.name == "d" })?.value,
              let data = base64URLDecode(d),
              String(data: data, encoding: .utf8) != nil,
              let entries = try? JSONSerialization.jsonObject(with: data) as? [Any] else { return nil }
        let links = entries.compactMap { entry -> PairingLink? in
            guard let e = entry as? [String: Any],
                  let code = e["c"] as? String, !code.isEmpty else { return nil }
            let urls = (e["u"] as? [Any] ?? []).compactMap { ($0 as? String).flatMap(serverURL) }
            guard !urls.isEmpty else { return nil }
            let name = (e["n"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? "Server"
            return PairingLink(name: name, code: code, urls: urls)
        }
        return links.isEmpty ? nil : links
    }

    /// A base URL, `http(s)://host[:port]`, without the trailing `/` it may
    /// have; nil for anything else, such as a URL with a path. (`URL(string:)`
    /// alone takes "not a url", as a relative URL.)
    static func serverURL(_ s: String) -> URL? {
        guard let c = URLComponents(string: s), let scheme = c.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              let host = c.host, !host.isEmpty,
              c.path.isEmpty || c.path == "/",
              c.query == nil, c.fragment == nil, c.user == nil, c.password == nil else { return nil }
        return URL(string: c.path.isEmpty ? s : String(s.dropLast()))
    }

    /// Base64url, padded or not; a `+` or `/` (plain base64) makes it invalid.
    static func base64URLDecode(_ s: String) -> Data? {
        guard !s.contains("+"), !s.contains("/") else { return nil }
        var b = s.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
        while b.hasSuffix("=") { b.removeLast() }
        if b.count % 4 == 1 { return nil }
        b += String(repeating: "=", count: (4 - b.count % 4) % 4)
        return Data(base64Encoded: b)
    }
}

/// What a pairing link asks for: one server (`remoteagent://pair`) or
/// several (`remoteagent://pairall`).
public enum PairingRequest: Hashable, Sendable {
    case link(PairingLink)
    case bundle([PairingLink])

    public init?(string: String) {
        if let link = PairingLink(string: string) {
            self = .link(link)
        } else if let links = PairingBundle.parse(string) {
            self = .bundle(links)
        } else {
            return nil
        }
    }

    /// The one server of a `pair` link.
    public var single: PairingLink? {
        if case .link(let l) = self { l } else { nil }
    }

    public var links: [PairingLink] {
        switch self {
        case .link(let l): [l]
        case .bundle(let ls): ls
        }
    }
}

public struct PairResult: Decodable, Sendable {
    public var serverId: String
    public var name: String
    public var protocolVersion: Int
    public var version: String
    public var token: String
    public var deviceId: String
}

public enum Pairing {
    /// Redeems the pairing code against each URL in order. Returns the result
    /// and the URL that worked.
    public static func pair(_ link: PairingLink, deviceName: String) async throws -> (PairResult, URL) {
        var lastError: Error = RPCError(code: "unreachable", message: "No server address was reachable")
        for base in link.urls {
            var req = URLRequest(url: base.appending(path: "v1/pair"))
            req.httpMethod = "POST"
            req.timeoutInterval = 6
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONEncoder().encode(["code": link.code, "deviceName": deviceName])
            do {
                let (data, resp) = try await URLSession.shared.data(for: req)
                let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
                if status == 200 {
                    return (try WireCoding.decoder().decode(PairResult.self, from: data), base)
                }
                if let e = try? JSONDecoder().decode(RPCError.self, from: data) {
                    throw e // the server answered; trying other URLs won't help
                }
                lastError = RPCError(code: "http", message: "Server returned HTTP \(status)")
            } catch let e as RPCError {
                throw e
            } catch {
                lastError = error
            }
        }
        throw lastError
    }

    struct Health: Decodable { var serverId: String }

    /// Asks each of the link's URLs for its server's id (`GET /v1/health`,
    /// which needs no token) and returns the first answer, or nil when none
    /// answers in time. Pairing doesn't need it: it tells which servers the
    /// app has paired already.
    public static func serverID(_ link: PairingLink, timeout: TimeInterval = 3) async -> String? {
        await withTaskGroup(of: String?.self) { group in
            for base in link.urls {
                group.addTask {
                    var req = URLRequest(url: base.appending(path: "v1/health"))
                    req.timeoutInterval = timeout
                    guard let (data, resp) = try? await URLSession.shared.data(for: req),
                          (resp as? HTTPURLResponse)?.statusCode == 200 else { return nil }
                    return (try? JSONDecoder().decode(Health.self, from: data))?.serverId
                }
            }
            for await id in group {
                if let id {
                    group.cancelAll()
                    return id
                }
            }
            return nil
        }
    }
}
