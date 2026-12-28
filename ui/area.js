// Lets the user confirm the detected video or drag their own box. Resolves to coordinates or null.
new Promise(resolve => {
  const RESERVE = 100; // room for browser bars, which push the page down once recording starts
  const o = document.createElement("div");
  o.setAttribute("popover", "manual");
  o.style.cssText = "all:initial;position:fixed;inset:0;width:100vw;height:100vh;margin:0;border:0;padding:0;background:transparent;cursor:crosshair;overflow:hidden;touch-action:none";
  const mk = (css, parent = o, tag = "div") => { const d = document.createElement(tag); d.style.cssText = "all:initial;box-sizing:border-box;" + css; parent.append(d); return d };
  const font = "font:15px/1.45 'Segoe UI',sans-serif;color:#fff;";
  const maxY = () => innerHeight - RESERVE;
  mk(`position:absolute;left:0;right:0;bottom:0;height:${RESERVE}px;background:repeating-linear-gradient(45deg,rgba(0,0,0,.75) 0 12px,rgba(40,40,40,.75) 12px 24px);pointer-events:none`);
  const box = mk("position:absolute;border:3px solid #4fc1b8;box-shadow:0 0 0 9999px rgba(0,0,0,.55);pointer-events:none;display:none");
  const dot = mk("position:absolute;width:26px;height:26px;margin:-13px 0 0 -13px;border:3px solid #fff;border-radius:50%;background:#ff6b57;pointer-events:none;display:none");
  const shade = mk("position:absolute;inset:0;background:rgba(0,0,0,.55);pointer-events:none");
  const card = mk("position:absolute;right:20px;bottom:20px;width:320px;padding:18px 20px;background:#15181b;border:1px solid #4fc1b8;border-radius:8px;display:block;cursor:default");
  const head = mk(font + "display:block;font-weight:600;font-size:17px;margin-bottom:6px", card), text = mk(font + "display:block", card);
  const row = mk("display:flex;gap:8px;margin-top:14px", card);
  const button = (label, main, f) => { const b = mk(font + `cursor:pointer;white-space:nowrap;font-weight:600;padding:9px 14px;border-radius:6px;border:1px solid #4fc1b8;${main ? "background:#4fc1b8;color:#0c1413" : ""}`, row, "button"); b.textContent = label; b.onclick = f };
  card.onpointerdown = card.onpointermove = card.onpointerup = e => e.stopPropagation();
  let a = null, r = null, p = null, step = "draw", drawn = false;
  const end = v => { removeEventListener("keydown", key, true); o.remove(); resolve(v) };
  const key = e => { if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); end(null) } };
  const show = () => {
    shade.style.display = r ? "none" : "block"; box.style.display = r ? "block" : "none"; dot.style.display = p ? "block" : "none";
    if (r) Object.assign(box.style, { left: r.x + "px", top: r.y + "px", width: r.w + "px", height: r.h + "px" });
    if (p) Object.assign(dot.style, { left: p.x + "px", top: p.y + "px" });
  };
  const say = (h, t, ...bs) => { head.textContent = h; text.textContent = t; row.replaceChildren(); bs.forEach(b => button(...b)) };
  const save = () => end({ x: Math.round(r.x), y: Math.round(r.y), w: Math.round(r.w), h: Math.round(r.h), px: Math.round(p.x), py: Math.round(p.y), vw: innerWidth });
  const cancel = ["Cancel", false, () => end(null)];
  const confirm = found => { step = "confirm"; show(); say(found ? "Is this the video?" : "Ready", "Red dot = play button.", ["Use this", true, save], ["Move dot", false, spot], ["Redraw", false, draw]) };
  const spot = () => { step = "spot"; say("Click the play button", "", cancel) };
  const draw = () => { step = "draw"; r = p = null; show(); say("Drag around the video", "Hold and drag, corner to corner.", cancel) };
  const pt = e => ({ x: Math.min(Math.max(e.clientX, 0), innerWidth), y: Math.min(Math.max(e.clientY, 0), maxY()) });
  addEventListener("keydown", key, true);
  o.addEventListener("wheel", e => e.preventDefault(), { passive: false });
  o.onpointerdown = e => { e.preventDefault(); if (step === "confirm") { draw() } if (step === "draw") { a = pt(e); card.style.opacity = ".25"; o.setPointerCapture(e.pointerId) } };
  o.onpointermove = e => { if (!a) return; const b = pt(e); r = { x: Math.min(a.x, b.x), y: Math.min(a.y, b.y), w: Math.abs(a.x - b.x), h: Math.abs(a.y - b.y) }; show() };
  o.onpointerup = e => {
    card.style.opacity = "1";
    if (step === "spot") { p = pt(e); confirm(false); return }
    if (!a) return; a = null;
    if (!r || r.w < 100 || r.h < 60) { r = null; show(); head.textContent = "Hold the button while moving"; text.textContent = "Drag from corner to corner."; return }
    p = { x: r.x + r.w / 2, y: r.y + r.h / 2 }; confirm(false);
  };
  // Suggest the largest video or embedded player that is fully in view.
  const best = [...document.querySelectorAll("video,iframe")].map(e => e.getBoundingClientRect())
    .filter(b => b.width >= 200 && b.height >= 100 && b.left >= 0 && b.top >= 0 && b.right <= innerWidth + 1 && b.bottom <= maxY() + 1)
    .sort((m, n) => n.width * n.height - m.width * m.height)[0];
  document.documentElement.append(o); o.showPopover();
  if (best) { r = { x: best.x, y: best.y, w: best.width, h: best.height }; p = { x: r.x + r.w / 2, y: r.y + r.h / 2 }; confirm(true) } else draw();
})
