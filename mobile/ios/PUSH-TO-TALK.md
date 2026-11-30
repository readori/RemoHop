# Push-to-talk: viewer voice on a sharing iPhone

Status: research note, nothing built. Facts about iOS that I could not confirm are marked "unverified".

## Question

While an iPhone shares its screen through RemoHop and the owner is in OTHER apps (RemoHop itself is in the background), can a viewer speak and have the owner hear it on the phone? Today the host runs in the broadcast upload extension (`RemoHopBroadcast/SampleHandler.swift`, about 50 MB memory limit, video only, `processSampleBuffer` ignores `.audioApp` and `.audioMic`). The main app has no `UIBackgroundModes` and no microphone key in `Info.plist`. It asks for a short `beginBackgroundTask` in `enterBackground()` and is otherwise suspended. Both targets only have the app group and `com.apple.developer.usernotifications.time-sensitive` entitlements. On the Go side, `desktop.audio` (`internal/svc/desktop/audio.go`) is host to viewer only: ffmpeg to Opus, 48 kHz, 20 ms frames, wire frame `'A'` with a header carrying the capture time. It is registered with `perm.Screen`. `internal/mobile/host.go` offers only `perm.Screen` and `perm.Info` (plus `perm.Input` when control is on), and the iOS host has no audio source. That changes with item 1a: the owner has chosen that the iPhone microphone goes to viewers ON by default (the owner can turn it off), captured as ReplayKit's `.audioMic` in the extension. A broadcast also ends when the phone is locked (seen on a device in iShare-R1), so anything that lives in the extension runs only while the screen is shared.

## Where audio could play

**1. Broadcast upload extension (where the Go host already runs).**
- Plays while the owner is in another app: it probably can, since the extension keeps running for the whole broadcast (and only then: locking the phone ends it). Whether playback from it is allowed is unverified. Apple documents the extension for capture and upload. I know of no documented ban on playing audio, and no documented guarantee that it works.
- Memory: the hard limit is about 50 MB and is already shared by the Go core, the H.264 encoder and QUIC. An Opus decoder and a playback engine are small (a few MB), but the headroom is unmeasured (unverified).
- `AVAudioSession` activation for playback: `setCategory(.playback)` and `setActive(true)` from an extension process is unverified. It may fail, or may be silenced by the system. It would have to be tested on a device.
- Entitlement / plist / background mode: none documented for this case. The extension has no `UIBackgroundModes` key of its own. The microphone is not needed for playback.
- App Review: low visibility, because review sees only a screen-share extension. Playing unrelated audio from it is not what the extension point is for. If it works, review risk is probably low (unverified).

**2. Main app with `UIBackgroundModes` = `audio`.**
- Plays while the owner is in another app: only if the app is already playing or has an active `AVAudioSession` when it goes to the background. A sleeping silent audio session started in the foreground is the usual trick. An app that is suspended cannot be woken to start playback. The extension could not start the app either (an extension cannot open the containing app, unverified for broadcast extensions). With no audio session, iOS suspends the app within seconds, as `RemoHopApp.swift` already notes.
- Needs: `UIBackgroundModes` with `audio` in the app `Info.plist`, `AVAudioSession` category `.playback`. No entitlement is needed.
- App Review: guideline 2.5.4 says multitasking apps may use background services only for their intended purposes, and lists audio for "persistent audio" apps. A silent or idle loop kept alive just to stay awake is the pattern that gets rejected. Playing the viewer's voice for real is arguably legitimate, but keeping a session open while nothing plays is not. Rejection risk: high for the keepalive, medium for real playback only.
- Also needs a channel from the extension to the app (the app group could carry data) and a running Go core in the app. Today the host lives only in the extension by design.

**3. PushToTalk framework (iOS 16+).**
- Plays while the owner is in another app: yes. This is what the framework is for. `PTChannelManager` joins a channel, the system keeps the app able to run in the background, and an incoming `pushtotalk` APNs push wakes the app and gives it an audio session to play the voice. It shows system UI (Dynamic Island, Lock Screen and status bar).
- Needs: the Push to Talk capability (`com.apple.developer.push-to-talk` entitlement, which Apple grants on request, unverified for the exact process), `UIBackgroundModes` with `push-to-talk` (and `audio` is not required for the framework, unverified), the app must join a channel with `PTChannelManager`, and an APNs token for `pushtotalk` pushes (topic `<bundle id>.voip-ptt`, push type `pushtotalk`).
- Server: it needs a push server holding the APNs key and sending to the owner's device when a viewer speaks. RemoHop is peer to peer and has no APNs sender and no server that knows device tokens. Adding one would add infrastructure, a privacy story and a dependency that the product does not have today.
- Fit problems: it is designed for walkie-talkie apps, and the system shows a talk UI. Whether it works when the audio arrives over a P2P QUIC session rather than through push is unverified. Normally the push wakes the app, and the app then fetches the audio from its own transport, which is also unverified for a session whose Go host lives in the extension.
- App Review: acceptable only for a real push-to-talk feature. RemoHop is a remote-desktop app, so the case would need justification. Apple vets the entitlement request (unverified how strict). Medium to high risk.

**4. Local notification with a short recorded clip as the sound.**
- Plays while the owner is in another app: yes, the system plays the notification sound, and the app need not run. The clip must be a file the system can find. Apple's `UNNotificationSound` documentation lists where it looks: `Library/Sounds` of the app's container, `Library/Sounds` of the app's shared group containers, and the main bundle. The extension already shares the app group with the app (`AppGroup.containerURL`), so it can write the clip to `Library/Sounds` in the group container and name it with `UNNotificationSound(named:)`.
- Scheduling from the extension is not new: it already posts the time-sensitive request notifications (`BroadcastHost.postNotification`). The sound is chosen at scheduling time, by the process that has the audio, which is the extension.
- To check on a device: that a clip written just before scheduling is played (use a new file name per clip in case iOS caches sounds by name), and when old clips are deleted.
- Only while sharing: the extension receives the clip, and the broadcast ends when the phone is locked, so a viewer cannot reach a locked phone this way.
- Limits: the sound must be under 30 seconds, otherwise the default sound plays. Formats are Linear PCM, MuLaw, ALaw or IMA4, in an AIFF, WAV or CAF container. Opus is not accepted, so the clip must be converted first.
- Needs: notification permission (already used for time-sensitive notifications), no background mode. Time-sensitive level helps get through Focus.
- Not live. The owner hears a clip after the viewer finishes and after a notification banner appears, and the owner sees the banner. This is a message, not talk. Latency is seconds.
- App Review: low risk. It is an ordinary notification use, though a stream of sound notifications may be seen as spam.

## Echo and the microphone

The microphone side is in the extension: ReplayKit delivers `RPSampleBufferType.audioMic` to `processSampleBuffer`, and it is only available if the broadcast is started with the mic enabled (the user toggles it in the broadcast picker). The viewer's voice, however, would play in another process (the app, or the PushToTalk system path), or in the same extension.

- Voice-processing I/O (`kAudioUnitSubType_VoiceProcessingIO`) and `AVAudioSession` mode `.voiceChat` (or `.videoChat`) do echo cancellation inside one audio session that does both input and output. The canceller needs the render signal as its reference.
- If capture is in the extension (ReplayKit's mic, a raw capture that does not go through the voice-processing unit) and playback is in another process, the canceller does not see the playback signal. So I expect that it does not remove the viewer's own voice from the mic. That the system AEC is process-wide or applies to ReplayKit's mic samples is unverified; my expectation is that it does not.
- If both capture and playback were in the same process with voice processing, AEC would work. That means either 1 (playback in the extension and mic captured by the extension itself through an `AVAudioEngine` with voice processing, but its microphone access from the extension is unverified and the system's broadcast mic may conflict) or 3 (PushToTalk, whose audio session is built for this, but then the mic is captured by the app, not by ReplayKit).
- Practical mitigation that does not depend on AEC: push-to-talk is half duplex. While a viewer speaks, the host mutes the `audioMic` forward (on by default once item 1a lands) and does not forward `.audioApp`. Ducking the viewer's voice is not needed. The owner using the loudspeaker is the case where echo into the viewer's own audio would otherwise appear, so the viewer would hear their own voice back about a round trip later. Half duplex avoids that.
- Today the host forwards no iPhone audio at all (video only). With item 1a the mic is forwarded by default, so echo becomes an issue as soon as anything plays a viewer's voice on the phone, candidate 4 included: a clip played as a notification sound goes back into the mic, and the viewer hears their own message a moment later. The extension knows the clip's length when it schedules the notification, so it can mute the mic forward for that long.

## Protocol sketch

Smallest change if candidate 1 is proven on a device:

- Reuse the `desktop.audio` Opus framing in reverse: a new frame type, say `'a'`, from viewer to host, with the same header layout (4 bytes sequence and flags, 8 bytes capture time) plus one Opus packet at 48 kHz mono and 20 ms. This keeps one wire codec and the browser's WebCodecs `AudioEncoder` (Opus) for encoding. The alternative is a separate peer service, `desktop.talk`, with its own stream. I prefer the separate service because `desktop.audio` is opened by the host's capture options and has no viewer-to-host direction today, and a new service gets its own permission entry.
- Permission: register the service with `perm.Screen`, so any viewer who can see the screen may talk. A stricter option is a new feature, but that needs a UI and policy change in `hostd`. I recommend `perm.Screen` plus the owner switch.
- Owner switch: "Allow viewers to speak", default OFF, stored with the other share settings in `internal/mobile/host.go` (next to `offeredFeatures`). When it is off the service is not offered, so the viewer's UI hides the button. Turning it on is only possible before a broadcast, or in the app while sharing.
- One speaker at a time: the host grants a talk token when the first viewer presses, refuses others with a short "busy" reply, and releases after the packets stop for about 500 ms or when the viewer lets go. Packets from non-holders are dropped.
- Host side on iOS: an Opus decoder (`AVAudioConverter`, which item 1a uses to encode Opus, should also decode it; whether libopus is within the Go core's reach through the build is unverified), a jitter buffer of 2 to 3 packets (60 ms), and an `AVAudioEngine` player node. Android and desktop hosts are out of scope.
- Viewer side: a press-and-hold button in the web UI using `getUserMedia` with `echoCancellation: true`, which is permitted because the viewer's own mic and speaker are in the same browser.
- Candidate 3 would add a push server and a different wake-up path; candidate 4 would add a "send a voice message" frame and a sound writer, with no live protocol.

## Recommendation

**Build a limited version: a viewer voice message delivered as a time-sensitive local notification sound (candidate 4), behind the owner switch, default OFF. Do not build live talk now.**

Why: it is the only option that is known to work while the owner is in another app, needs no new entitlement or background mode, needs no server, and is the least likely to hit App Review trouble. Candidates 2 and 3 are the ones that make live talk possible, but 2 invites a 2.5.4 rejection for a keepalive session and the app cannot be woken, and 3 needs an Apple-granted entitlement and an APNs server that RemoHop does not have. Candidate 1 is the cheapest live option but depends on unverified behaviour; spend one device day on a spike before deciding (activate a `.playback` session in the extension and play a tone while another app is in the foreground).

Main risks:
- Candidate 4's clip is written by the extension to `Library/Sounds` in the app group container (a documented location; the timing still needs a device check), and the 30 second and PCM/CAF limits apply. It is not live, which may not satisfy the real need, and it works only while sharing (a lock ends the broadcast).
- The extension's 50 MB limit (candidate 1 spike) and an unverified session activation.
- Echo (see above): with the mic on by default it applies to candidate 4's clips too, not only to live talk later; muting the mic forward while a viewer's voice plays (half duplex) is the mitigation.
- Privacy: viewers making noise on a phone at any time. Keep the switch OFF by default, tell the owner when a clip plays, and show who spoke.

Rough size: candidate 4 is about 5 files and 3 to 4 days (new service and wire frame in Go under `internal/svc`, one `host.go` setting, Swift clip writer and notification scheduling in the extension, a switch in `ShareScreenView.swift`, viewer button in the web UI), plus tests. The candidate 1 spike is about 1 day and 1 to 2 files. Live talk through candidate 3 would be about 10+ files, a server, and weeks including entitlement approval.
