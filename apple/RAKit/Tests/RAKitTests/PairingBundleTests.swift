import Foundation
import Testing
@testable import RAKit

/// The vectors every client's `pairall` link parser shares
/// (protocol/vectors/pairing_bundle.json); the Mac client also checks its
/// encoder against `encode`.
struct PairingBundleTests {
    struct Vectors: Decodable {
        struct Server: Decodable { var name: String; var code: String; var urls: [String] }
        struct Case: Decodable { var link: String; var servers: [Server] }
        var encode: [Case]
        var decode: [Case]
        var invalid: [String]
    }

    func load() throws -> Vectors {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appending(path: "../../../../protocol/vectors/pairing_bundle.json").standardized
        return try JSONDecoder().decode(Vectors.self, from: Data(contentsOf: url))
    }

    func check(_ c: Vectors.Case) {
        let links = PairingBundle.parse(c.link)
        #expect(links?.map(\.name) == c.servers.map(\.name), "\(c.link)")
        #expect(links?.map(\.code) == c.servers.map(\.code), "\(c.link)")
        #expect(links?.map { $0.urls.map(\.absoluteString) } == c.servers.map(\.urls), "\(c.link)")
        #expect(PairingRequest(string: c.link) == links.map { .bundle($0) }, "\(c.link)")
    }

    @Test func decodes() throws {
        let v = try load()
        #expect(v.decode.count >= 5)
        for c in v.decode { check(c) }
    }

    /// The links the Mac makes read back as their servers.
    @Test func readsEncodedLinks() throws {
        let v = try load()
        #expect(!v.encode.isEmpty)
        for c in v.encode { check(c) }
    }

    @Test func rejectsInvalid() throws {
        let v = try load()
        #expect(v.invalid.count >= 5)
        for s in v.invalid {
            #expect(PairingBundle.parse(s) == nil, "\(s)")
            #expect(PairingLink(string: s) == nil, "\(s)")
            #expect(PairingRequest(string: s) == nil, "\(s)")
        }
    }

    @Test func singleLinkStaysSingle() throws {
        let s = "remoteagent://pair?v=1&name=studio&code=abc&url=http%3A%2F%2F10.0.0.2%3A7421"
        let link = try #require(PairingLink(string: s))
        #expect(PairingRequest(string: s) == .link(link))
        #expect(PairingBundle.parse(s) == nil)
    }
}
