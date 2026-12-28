// Runs inside the video page. Talks to embedded Vimeo players using Vimeo's own message API.
(() => {
  if (window.__vr) return;
  const HOST = "__PLAYER_HOST__";
  const waiting = new Map(), ended = new WeakSet();
  const hostOf = f => { try { return new URL(f.src).host } catch { return "" } };
  const frames = () => [...document.querySelectorAll("iframe")].filter(f => hostOf(f) === HOST);
  // Identify a video by its player address; tracking parameters can change between loads.
  const key = f => { const u = new URL(f.src); return u.pathname.startsWith("/video/") ? u.origin + u.pathname : f.src };
  addEventListener("message", ev => {
    if (!frames().some(f => f.contentWindow === ev.source)) return;
    let d = ev.data;
    if (typeof d === "string") { try { d = JSON.parse(d) } catch { return } }
    if (!d) return;
    if (d.event === "ended" || d.event === "finish") ended.add(ev.source);
    const method = d.event === "error" ? d.data && d.data.method : d.method;
    const m = waiting.get(ev.source), list = m && m[method];
    if (list && list.length) list.shift()(d.event === "error" ? null : d.value);
  });
  const call = (f, method, value, ms = 3000) => new Promise(res => {
    const w = f.contentWindow;
    if (!waiting.has(w)) waiting.set(w, {});
    const q = (waiting.get(w)[method] ||= []);
    let t;
    const done = v => { clearTimeout(t); res(v) };
    t = setTimeout(() => { const i = q.indexOf(done); if (i >= 0) q.splice(i, 1); res(undefined) }, ms);
    q.push(done);
    w.postMessage(value === undefined ? { method } : { method, value }, new URL(f.src).origin);
  });
  window.__vr = {
    frame: i => frames()[i],
    count: () => frames().length,
    list: () => Promise.all(frames().map(async (f, i) => {
      const [title, duration] = await Promise.all([call(f, "getVideoTitle"), call(f, "getDuration")]);
      return { src: key(f), title: title || "", duration: +duration || 0 };
    })),
    find: k => frames().findIndex(f => key(f) === k),
    ready: async i => {
      const f = frames()[i];
      f.loading = "eager"; f.scrollIntoView({ block: "center" });
      for (let n = 0; n < 10; n++) {
        const d = await call(f, "getDuration", undefined, 2000);
        if (d) { call(f, "addEventListener", "ended", 1); return +d }
      }
      return 0;
    },
    call: (i, m, v) => call(frames()[i], m, v).then(x => x === undefined ? null : x),
    clearEnded: i => { ended.delete(frames()[i].contentWindow) },
    state: async i => {
      const f = frames()[i];
      if (!f) return { gone: true };
      const [t, p, e] = await Promise.all([call(f, "getCurrentTime"), call(f, "getPaused"), call(f, "getEnded")]);
      return { time: t ?? -1, paused: !!p, ended: !!e || ended.has(f.contentWindow) };
    },
    // While a tab is being captured, fullscreen fills the capture area at its full resolution.
    fill: async i => {
      const f = frames()[i], b = f.getBoundingClientRect();
      if (b.width < 50 || b.height < 50) return { hidden: true };
      f.style.setProperty("border", "0", "important");
      await f.requestFullscreen();
    },
    size: () => ({ w: innerWidth * devicePixelRatio, h: innerHeight * devicePixelRatio, full: !!document.fullscreenElement }),
    restore: () => document.fullscreenElement && document.exitFullscreen()
  };
})()
