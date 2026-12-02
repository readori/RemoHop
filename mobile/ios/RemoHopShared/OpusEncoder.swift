import AVFoundation
import CoreMedia

/// Receives the encoder's packets, on the thread that appended the sound.
protocol OpusEncoderOutput: AnyObject {
    /// One Opus packet of `frameMS` milliseconds, valid only during the call.
    /// `captureMicros` is when its first sample was captured, in Unix microseconds.
    func opusPacket(_ data: UnsafeRawBufferPointer, captureMicros: Int64)
}

/// The shared screen's sound for viewers: ReplayKit's app audio and, when
/// the owner switched the microphone on in the system's broadcast sheet,
/// the microphone, each converted to mono at 48 kHz, mixed, and encoded as
/// Opus (AudioToolbox's encoder) in packets of the length the core asks for.
/// The core's provided audio (internal/mobile/host.go) sends them to
/// viewers in the same wire form as a desktop host's ffmpeg/libopus stream.
///
/// The two sources come on their own schedules, so each has a queue of
/// samples. A packet is made when every source that is still delivering
/// has a packet's worth; a source that has sent nothing for `idle` counts
/// as silence, so the microphone alone, or the app sound alone, still flows.
/// A queue never holds more than `maxBacklog` samples (the oldest go), which
/// bounds memory (about 200 KB) and latency in the broadcast extension.
///
/// ReplayKit may send no app audio at all while the phone plays nothing.
/// So, like a desktop host, the encoder sends silent packets while every
/// source is idle (a timer every 100 ms), and the viewer's stream never
/// stalls: sound that starts later is heard at once.
///
/// Nothing is converted while no viewer listens (between stop and start).
/// Thread-safe; the output is called outside the lock, so it may call into
/// the core even while the core is calling `start` or `stop`.
final class OpusEncoder: @unchecked Sendable {
    enum Source: Int, CaseIterable {
        case app = 0
        case mic = 1
    }

    struct Stats: Equatable {
        var packets = 0
        var bytes = 0
        /// Samples dropped because a queue was full.
        var droppedSamples = 0
        var errors = 0
    }

    enum EncoderError: LocalizedError {
        case frameLength(Int)
        case unavailable

        var errorDescription: String? {
            switch self {
            case .frameLength(let ms): return "this phone cannot encode \(ms) ms Opus frames"
            case .unavailable: return "this phone's Opus encoder did not start"
            }
        }
    }

    static let sampleRate: Double = 48_000
    static let bitrate = 64_000
    static let idle: TimeInterval = 0.2
    static let maxBacklog = 24_000
    /// Frame lengths AudioToolbox's Opus encoder takes, in milliseconds.
    static let frameLengths = [10, 20, 40, 60]
    /// The most silent packets one timer tick makes up (0.5 s at 20 ms).
    static let maxSilentPackets = 25

    private weak var output: OpusEncoderOutput?
    private let lock = NSLock()
    private let pcm = AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: sampleRate, channels: 1, interleaved: false)!
    private var running = false
    private var frameSamples = 960
    private var opus: AVAudioConverter?
    private var opusFormat: AVAudioFormat?
    private var queues: [[Float]] = [[], []]
    /// Unix seconds of each queue's first sample (0: unknown).
    private var heads: [Double] = [0, 0]
    private var lastSeen: [Date] = [.distantPast, .distantPast]
    private var inputs: [Input?] = [nil, nil]
    /// Capture times of the frames given to the Opus encoder that have not
    /// come out yet (it may hold one back).
    private var pending: [Int64] = []
    private var stats = Stats()
    private var loggedFormat: [Bool] = [false, false]
    /// When the last packet's worth of sound was taken (Unix seconds).
    private var lastEmit: Double = 0
    private var timer: DispatchSourceTimer?
    private let timerQueue = DispatchQueue(label: "com.remohop.opus.silence")

    /// Logs a line (the extension's ExtLog); never called with the lock held.
    var log: ((String) -> Void)?

    private struct Input {
        let asbd: AudioStreamBasicDescription
        let format: AVAudioFormat
        let converter: AVAudioConverter
    }

    init(output: OpusEncoderOutput?) {
        self.output = output
    }

    deinit { timer?.cancel() }

    var isRunning: Bool {
        lock.lock()
        defer { lock.unlock() }
        return running
    }

    func snapshot() -> Stats {
        lock.lock()
        defer { lock.unlock() }
        return stats
    }

    /// Starts encoding packets of `frameMS` milliseconds (the core's StartAudio).
    func start(frameMS: Int) throws {
        guard Self.frameLengths.contains(frameMS) else { throw EncoderError.frameLength(frameMS) }
        let samples = Int(Self.sampleRate) * frameMS / 1000
        var asbd = AudioStreamBasicDescription(
            mSampleRate: Self.sampleRate, mFormatID: kAudioFormatOpus, mFormatFlags: 0,
            mBytesPerPacket: 0, mFramesPerPacket: UInt32(samples), mBytesPerFrame: 0,
            mChannelsPerFrame: 1, mBitsPerChannel: 0, mReserved: 0)
        guard let format = AVAudioFormat(streamDescription: &asbd),
              let converter = AVAudioConverter(from: pcm, to: format) else { throw EncoderError.unavailable }
        if converter.applicableEncodeBitRates?.contains(NSNumber(value: Self.bitrate)) ?? true {
            converter.bitRate = Self.bitrate
        }
        lock.lock()
        defer { lock.unlock() }
        frameSamples = samples
        opus = converter
        opusFormat = format
        queues = [[], []]
        heads = [0, 0]
        lastSeen = [.distantPast, .distantPast]
        pending = []
        lastEmit = Date().timeIntervalSince1970
        running = true
        timer?.cancel()
        let t = DispatchSource.makeTimerSource(queue: timerQueue)
        t.schedule(deadline: .now() + 0.1, repeating: 0.1)
        t.setEventHandler { [weak self] in self?.fillSilence(now: Date()) }
        t.resume()
        timer = t
    }

    /// Stops encoding (nobody listens) and lets go of the queues.
    func stop() {
        lock.lock()
        defer { lock.unlock() }
        running = false
        timer?.cancel()
        timer = nil
        opus = nil
        opusFormat = nil
        queues = [[], []]
        pending = []
        inputs = [nil, nil]
    }

    /// Takes one of ReplayKit's audio buffers.
    func append(_ sample: CMSampleBuffer, source: Source) {
        guard CMSampleBufferDataIsReady(sample),
              let desc = CMSampleBufferGetFormatDescription(sample),
              let asbdPtr = CMAudioFormatDescriptionGetStreamBasicDescription(desc) else { return }
        let frames = CMSampleBufferGetNumSamples(sample)
        guard frames > 0 else { return }
        let age = CMTimeSubtract(CMClockGetTime(CMClockGetHostTimeClock()), CMSampleBufferGetPresentationTimeStamp(sample)).seconds
        let captured = Date().timeIntervalSince1970 - (age.isFinite && age >= 0 && age < 5 ? age : 0)
        var notes: [String] = []
        var packets: [(Data, Int64)] = []
        lock.lock()
        if running {
            if let samples = convert(sample, desc: desc, asbd: asbdPtr.pointee, frames: frames, source: source, notes: &notes) {
                enqueue(samples, source: source, captured: captured)
                packets = drain(now: Date(), notes: &notes)
            }
        }
        lock.unlock()
        for n in notes { log?(n) }
        guard let output else { return }
        for (d, t) in packets {
            d.withUnsafeBytes { output.opusPacket($0, captureMicros: t) }
        }
    }

    /// Mono Float32 samples at 48 kHz, or nil when the buffer cannot be read.
    private func convert(_ sample: CMSampleBuffer, desc: CMAudioFormatDescription, asbd: AudioStreamBasicDescription,
                         frames: Int, source: Source, notes: inout [String]) -> [Float]? {
        let i = source.rawValue
        if inputs[i] == nil || !Self.same(inputs[i]!.asbd, asbd) {
            var a = asbd
            var layout: AVAudioChannelLayout?
            var size = 0
            if let l = CMAudioFormatDescriptionGetChannelLayout(desc, sizeOut: &size) {
                layout = AVAudioChannelLayout(layout: l)
            }
            let format = layout.flatMap { AVAudioFormat(streamDescription: &a, channelLayout: $0) } ?? AVAudioFormat(streamDescription: &a)
            guard let format, format.streamDescription.pointee.mFormatID == kAudioFormatLinearPCM,
                  let converter = AVAudioConverter(from: format, to: pcm) else {
                stats.errors += 1
                if !loggedFormat[i] {
                    loggedFormat[i] = true
                    notes.append("sound: \(source) format not usable: \(Self.describe(asbd))")
                }
                return nil
            }
            converter.downmix = true
            inputs[i] = Input(asbd: asbd, format: format, converter: converter)
            notes.append("sound: \(source) is \(Self.describe(asbd))")
        }
        let input = inputs[i]!
        guard let inBuf = AVAudioPCMBuffer(pcmFormat: input.format, frameCapacity: AVAudioFrameCount(frames)) else { return nil }
        inBuf.frameLength = AVAudioFrameCount(frames)
        let st = CMSampleBufferCopyPCMDataIntoAudioBufferList(sample, at: 0, frameCount: Int32(frames), into: inBuf.mutableAudioBufferList)
        guard st == noErr else {
            stats.errors += 1
            return nil
        }
        return resample(inBuf, with: input.converter)
    }

    private func resample(_ inBuf: AVAudioPCMBuffer, with converter: AVAudioConverter) -> [Float]? {
        let ratio = Self.sampleRate / inBuf.format.sampleRate
        let capacity = AVAudioFrameCount((Double(inBuf.frameLength) * ratio).rounded(.up)) + 64
        guard let outBuf = AVAudioPCMBuffer(pcmFormat: pcm, frameCapacity: capacity) else { return nil }
        var fed = false
        var error: NSError?
        // .noDataNow, never .endOfStream: the converter keeps its resampler
        // state for the next buffer.
        let status = converter.convert(to: outBuf, error: &error) { _, inStatus in
            if fed {
                inStatus.pointee = .noDataNow
                return nil
            }
            fed = true
            inStatus.pointee = .haveData
            return inBuf
        }
        guard status != .error, let ch = outBuf.floatChannelData else {
            stats.errors += 1
            return nil
        }
        return Array(UnsafeBufferPointer(start: ch[0], count: Int(outBuf.frameLength)))
    }

    private func enqueue(_ samples: [Float], source: Source, captured: Double) {
        let i = source.rawValue
        if queues[i].isEmpty { heads[i] = captured }
        queues[i].append(contentsOf: samples)
        lastSeen[i] = Date()
        let over = queues[i].count - Self.maxBacklog
        if over > 0 {
            queues[i].removeFirst(over)
            heads[i] += Double(over) / Self.sampleRate
            stats.droppedSamples += over
        }
    }

    /// Mixes and encodes every packet that is ready.
    private func drain(now: Date, notes: inout [String]) -> [(Data, Int64)] {
        var out: [(Data, Int64)] = []
        let n = frameSamples
        while true {
            let live = Source.allCases.map { s in now.timeIntervalSince(lastSeen[s.rawValue]) < Self.idle }
            let full = queues.map { $0.count >= n }
            // Every live source must have a packet's worth, and someone must.
            guard full.contains(true), !zip(live, full).contains(where: { $0 && !$1 }) else { break }
            var mix = [Float](repeating: 0, count: n)
            var start: Double = 0
            for i in queues.indices where !queues[i].isEmpty {
                let k = min(n, queues[i].count)
                queues[i].withUnsafeBufferPointer { q in
                    for j in 0..<k { mix[j] += q[j] }
                }
                if start == 0 || (heads[i] > 0 && heads[i] < start) { start = heads[i] }
                queues[i].removeFirst(k)
                heads[i] += Double(k) / Self.sampleRate
            }
            for j in 0..<n { mix[j] = max(-1, min(1, mix[j])) }
            out.append(contentsOf: encode(mix, captured: start, notes: &notes))
            lastEmit = now.timeIntervalSince1970
        }
        return out
    }

    /// While every source is idle, makes up the packets that would have come
    /// since the last one: what is left in the queues, then silence.
    func fillSilence(now: Date) {
        var notes: [String] = []
        var packets: [(Data, Int64)] = []
        lock.lock()
        if running, !Source.allCases.contains(where: { now.timeIntervalSince(lastSeen[$0.rawValue]) < Self.idle }) {
            let n = frameSamples
            let frame = Double(n) / Self.sampleRate
            let t = now.timeIntervalSince1970
            var due = Int((t - lastEmit) / frame)
            if due > Self.maxSilentPackets {
                lastEmit = t - Double(Self.maxSilentPackets) * frame
                due = Self.maxSilentPackets
            }
            for _ in 0..<max(due, 0) {
                var mix = [Float](repeating: 0, count: n)
                for i in queues.indices where !queues[i].isEmpty {
                    let k = min(n, queues[i].count)
                    for j in 0..<k { mix[j] = max(-1, min(1, mix[j] + queues[i][j])) }
                    queues[i].removeFirst(k)
                    heads[i] += Double(k) / Self.sampleRate
                }
                packets.append(contentsOf: encode(mix, captured: lastEmit, notes: &notes))
                lastEmit += frame
            }
        }
        lock.unlock()
        for m in notes { log?(m) }
        guard let output else { return }
        for (d, c) in packets {
            d.withUnsafeBytes { output.opusPacket($0, captureMicros: c) }
        }
    }

    /// Encodes one frame; the encoder may hand back nothing yet, or more than one packet.
    private func encode(_ frame: [Float], captured: Double, notes: inout [String]) -> [(Data, Int64)] {
        guard let opus, let opusFormat,
              let inBuf = AVAudioPCMBuffer(pcmFormat: pcm, frameCapacity: AVAudioFrameCount(frame.count)) else { return [] }
        inBuf.frameLength = AVAudioFrameCount(frame.count)
        frame.withUnsafeBufferPointer { inBuf.floatChannelData![0].update(from: $0.baseAddress!, count: frame.count) }
        pending.append(captured > 0 ? Int64(captured * 1_000_000) : 0)
        let maxPacket = max(opus.maximumOutputPacketSize, 1500)
        let outBuf = AVAudioCompressedBuffer(format: opusFormat, packetCapacity: 4, maximumPacketSize: maxPacket)
        var fed = false
        var error: NSError?
        let status = opus.convert(to: outBuf, error: &error) { _, inStatus in
            if fed {
                inStatus.pointee = .noDataNow
                return nil
            }
            fed = true
            inStatus.pointee = .haveData
            return inBuf
        }
        if status == .error {
            stats.errors += 1
            if stats.errors == 1 { notes.append("sound: Opus encoding failed: \(error?.localizedDescription ?? "?")") }
            pending.removeAll()
            return []
        }
        var out: [(Data, Int64)] = []
        guard let descs = outBuf.packetDescriptions else { return out }
        for p in 0..<Int(outBuf.packetCount) {
            let d = descs[p]
            let size = Int(d.mDataByteSize)
            guard size > 0 else { continue }
            let bytes = Data(bytes: outBuf.data.advanced(by: Int(d.mStartOffset)), count: size)
            let t = pending.isEmpty ? 0 : pending.removeFirst()
            out.append((bytes, t))
            stats.packets += 1
            stats.bytes += size
        }
        // The encoder's look-ahead never grows past a few frames.
        if pending.count > 4 { pending.removeFirst(pending.count - 4) }
        return out
    }

    static func same(_ a: AudioStreamBasicDescription, _ b: AudioStreamBasicDescription) -> Bool {
        a.mSampleRate == b.mSampleRate && a.mFormatID == b.mFormatID && a.mFormatFlags == b.mFormatFlags
            && a.mBytesPerPacket == b.mBytesPerPacket && a.mFramesPerPacket == b.mFramesPerPacket
            && a.mBytesPerFrame == b.mBytesPerFrame && a.mChannelsPerFrame == b.mChannelsPerFrame
            && a.mBitsPerChannel == b.mBitsPerChannel
    }

    static func describe(_ a: AudioStreamBasicDescription) -> String {
        let float = a.mFormatFlags & kAudioFormatFlagIsFloat != 0
        let big = a.mFormatFlags & kAudioFormatFlagIsBigEndian != 0
        return "\(Int(a.mSampleRate)) Hz, \(a.mChannelsPerFrame) ch, \(a.mBitsPerChannel)-bit \(float ? "float" : "int")\(big ? " big-endian" : "")"
    }
}
