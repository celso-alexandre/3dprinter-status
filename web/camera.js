const tell = (state, detail) => parent.postMessage({ camera: state, detail }, "*");
let isStarted = false;

async function play(ticket) {
  AgoraRTC.setLogLevel(4);
  AgoraRTC.disableLogUpload();
  const client = AgoraRTC.createClient({ mode: "live", codec: "h264", role: "host" });
  const isPrinter = user => !ticket.printer_uid || String(user.uid) === String(ticket.printer_uid);
  client.on("user-published", async (user, kind) => {
    if (kind !== "video" || !isPrinter(user)) return;
    try {
      await client.subscribe(user, "video");
      const video = document.getElementById("video");
      video.srcObject = new MediaStream([user.videoTrack.getMediaStreamTrack()]);
      await video.play();
      tell("live");
    } catch (error) {
      tell("failed", String(error.code || error.name));
    }
  });
  client.on("user-left", user => { if (isPrinter(user)) tell("ended"); });
  client.on("token-privilege-did-expire", () => tell("ended"));
  client.on("connection-state-change", (state, _, reason) => { if (state === "DISCONNECTED") tell("failed", String(reason || "")); });
  if (ticket.mode && ticket.mode !== "none") {
    client.setEncryptionConfig(ticket.mode, ticket.key, Uint8Array.from(atob(ticket.salt), letter => letter.charCodeAt(0)));
  }
  await client.join(ticket.app_id, ticket.channel, ticket.token || null, ticket.viewer_uid || null);
  tell("joined");
}

addEventListener("message", event => {
  if (event.source !== parent || isStarted || !event.data?.ticket) return;
  isStarted = true;
  play(event.data.ticket).catch(error => tell("failed", String(error.code || error.name)));
});
tell(window.AgoraRTC && window.RTCPeerConnection && window.crypto?.subtle ? "ready" : "unsupported");
