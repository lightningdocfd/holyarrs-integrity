// The bridge and two-press flow are adapted from https://github.com/futureaeons/holyarrs-music-checks (MIT)
"use strict";
(function () {
  const NO_ANSWER = 30000, POLL = 2000, POLLS = 90, OFFERS = 3;
  const waiting = new Map();
  let seq = 0;

  function setTheme(t) {
    document.documentElement.dataset.theme = t;
    document.documentElement.style.colorScheme = t;
  }
  setTheme(new URLSearchParams(location.search).get("theme") === "dark" ? "dark" : "light");

  window.addEventListener("message", (e) => {
    if (e.source !== window.parent || !e.data) return;
    if (e.data.theme === "light" || e.data.theme === "dark") setTheme(e.data.theme);
    const done = waiting.get(e.data.id);
    if (done) {
      waiting.delete(e.data.id);
      done(e.data);
    }
  });

  async function api(method, path, body) {
    const r = await new Promise((resolve) => {
      const id = ++seq;
      waiting.set(id, resolve);
      window.parent.postMessage(body === undefined ? { id, method, path } : { id, method, path, body }, "*");
      setTimeout(() => {
        if (waiting.delete(id)) resolve({ status: 0 });
      }, NO_ANSWER);
    });
    if (r.status >= 200 && r.status < 300) {
      // an answer over HolyArrs' limit for pages arrives as success with nothing in it
      if (method === "GET" && !r.body) throw new Error("HolyArrs' answer was too big for this page. Replace the file from the title's page in HolyArrs.");
      return r.body || {};
    }
    const why = r.body && typeof r.body.error === "string" ? r.body.error : "";
    if (r.status === 0) throw new Error("No answer from HolyArrs.");
    throw new Error("HolyArrs answered " + r.status + (why ? ": " + why : "") + ".");
  }

  function el(tag, text, cls) {
    const e = document.createElement(tag);
    if (text !== undefined) e.textContent = text;
    if (cls) e.className = cls;
    return e;
  }

  function button(label, press) {
    const b = el("button", label);
    b.addEventListener("click", press);
    return b;
  }

  // HolyArrs hides folder paths from plugins, so a title is found by name and then proved by the file.
  // accents are dropped, as folders often lack them or spell them in two characters
  const words = (s) => s.normalize("NFKD").replace(/[\p{M}'\u2018\u2019]/gu, "").toLowerCase().replace(/[^\p{L}\p{N}]+/gu, " ").trim();
  // some names, such as [REC], are all brackets
  const norm = (s) => words((s || "").replace(/\{[^}]*\}|\[[^\]]*\]|\([^)]*\)/g, "")) || words((s || "").replace(/\{[^}]*\}|\([^)]*\)/g, "")) || words(s || "");

  function score(title, file) {
    const names = [title.name, title.provider_name, ...(title.other_names || [])].map(norm).filter(Boolean);
    let best = 0;
    // folder names, and the file's own name for a film kept without a folder
    for (const folder of file.places.flatMap((p) => p.path.replace(/\.[^./]+$/, "").split("/"))) {
      const want = norm(folder);
      if (!want) continue;
      if (names.includes(want)) best = Math.max(best, folder.includes("(" + title.year + ")") ? 110 : 100);
      const dated = norm(folder.replace(/\((\d{4})\)/g, " $1 ")); // keeps a bracketed year
      if (names.some((name) => (dated + " ").startsWith(name + " " + title.year + " "))) best = Math.max(best, 90); // a release-style name
      const parts = want.split(" ");
      for (const name of names) {
        const has = name.split(" ");
        const share = parts.filter((w) => has.includes(w)).length / Math.max(parts.length, has.length);
        if (share >= 0.5) best = Math.max(best, 50 * share);
      }
    }
    return best;
  }

  const inPlaces = (file, at) => Boolean(at) && file.places.some((p) => p.folder === at.folder && p.path === at.path);

  const fileID = (slot) => slot.file_id || (slot.file && slot.file.ID) || 0;

  const busy = (slot) => Boolean(slot.active_download_id || (slot.download && slot.download.active)) ||
    /download|grab|sent|sending|queued|import|decision/i.test(slot.state || "");

  // unchanged: HolyArrs' record of a file still shows the size and time it had when judged.
  function unchanged(file, f) {
    const facts = (f && f.MediaInfo) || {};
    return (!f || f.Size === undefined || f.Size === file.size) &&
      (facts.inspection_size === undefined || facts.inspection_size === file.size) &&
      (!facts.inspection_modified || !file.modified || String(facts.inspection_modified) === file.modified);
  }

  // locate finds the title and slot that hold a damaged file.
  async function locate(file) {
    const titles = [];
    let failed = null; // only matters when the other kind does not have the file
    for (const kind of ["movie", "show"]) { // apart, as a big library's list may not fit in one answer
      try {
        titles.push(...((await api("GET", "/api/v1/titles?kind=" + kind)).titles || []).filter((t) => t.kind === kind));
      } catch (e) {
        failed ||= e;
      }
    }
    const found = titles
      .map((t) => ({ t, n: score(t, file) })).filter((c) => c.n).sort((a, b) => b.n - a.n).slice(0, 10);
    if (!found.length) throw failed || new Error("No title in HolyArrs has this file.");
    let changed = false;
    const changedSince = "This file has changed since it was checked, so nothing is offered. A later scan checks it again.";
    const films = []; // a match in two titles cannot be told apart, so every candidate is asked
    for (const { t } of found) {
      if (t.kind === "movie") {
        // a film's slot names no path: its copies give the path below the Library folder, and the size
        const files = (await api("GET", "/api/v1/titles/" + t.id + "/copies")).files || [];
        for (const f of files) {
          // exact path: a looser match could take an unlisted copy in a subfolder for this one
          if (!file.places.some((p) => p.folder === "movies" && p.path === f.RelativePath)) continue;
          if (unchanged(file, f)) films.push({ t, f });
          else changed = true;
        }
        continue;
      }
      const episodes = (await api("GET", "/api/v1/titles/" + t.id + "/episodes")).episodes || [];
      const same = (s) => {
        if (!inPlaces(file, s.plugin_file)) return false;
        if (unchanged(file, s.file)) return true;
        changed = true;
        return false;
      };
      const hits = episodes.map((e) => (e.slots || []).filter(same)).filter((h) => h.length);
      if (hits.length > 1) throw new Error("This file holds more than one episode. Replace it from the show's page in HolyArrs.");
      if (hits.length) return { title: t.id, slot: hits[0].find(busy) || hits[0][0] }; // plugin_file is exact
    }
    if (films.length > 1) throw new Error("Two copies of this film look the same. Replace it from the title's page in HolyArrs.");
    if (films.length) {
      const { t, f } = films[0];
      const slots = ((await api("GET", "/api/v1/titles/" + t.id)).slots || []).filter((s) => fileID(s) === f.ID);
      if (slots.length) return { title: t.id, slot: slots.find(busy) || slots[0] };
    }
    if (changed) throw new Error(changedSince);
    throw failed || new Error("Found the title, but not which of its slots holds this file. Replace it from the title's page in HolyArrs.");
  }

  const plain = (name) => (name || "").toLowerCase().replace(/\.(mkv|mp4|avi|m4v|mov|webm)$/, "").replace(/[^\p{L}\p{N}]/gu, "");

  // suitable keeps this slot's releases refused for nothing but the copy already being good enough.
  function suitable(r, slot) {
    if (r.state === "turned_down" || r.turned_down_for) return false;
    if (r.slot_id && r.slot_id !== slot && !(r.slot_ids || []).includes(slot)) return false;
    const fails = (r.reasons || []).filter((x) => x.effect === "fail");
    if (!fails.length && (r.needs_force || r.outcome === "refused" || r.state === "refused")) return false;
    return fails.every((x) => x.code === "better.good_enough_already");
  }

  // find searches for a file; old gathers the names of its earlier picks, which a new search hides.
  async function find(file, old, say) {
    say("Finding the title…");
    const at = await locate(file);
    if (busy(at.slot)) throw new Error("A download is already running for this file, so nothing is offered.");
    const list = "/api/v1/titles/" + at.title + "/releases?limit=500&slot_id=" + at.slot.id;
    for (const r of (await api("GET", list)).releases || []) if (r.outcome === "chosen" || r.state === "chosen") old.add(plain(r.name));
    say("Searching…");
    await api("POST", "/api/v1/titles/" + at.title + "/search", { slot_id: at.slot.id, choose: false });
    for (let i = 0; i < POLLS; i++) {
      await new Promise((resolve) => setTimeout(resolve, POLL));
      const got = await api("GET", list);
      if ((got.running_job_ids || []).length) continue;
      const all = got.releases || [];
      const offers = all.filter((r) => suitable(r, at.slot.id)).map((r) => ({ r, at, same: old.has(plain(r.name)) }))
        .sort((a, b) => a.same - b.same || (b.r.seeders || 0) - (a.r.seeders || 0)).slice(0, OFFERS);
      return { offers, seen: all.length };
    }
    throw new Error("The search is still running. Try again in a few minutes.");
  }

  function card(file) {
    const box = el("div", undefined, "card");
    const status = el("p", "");
    const offers = el("div");
    const say = (text) => { status.textContent = text; };
    const buttons = [], old = new Set([plain(file.name)]);
    let sent = false;

    const start = button("Find a new copy", async () => {
      if (start.disabled) return;
      start.disabled = true;
      offers.replaceChildren();
      buttons.length = 0;
      try {
        const found = await find(file, old, say);
        say(found.offers.length ? "Pick a release:" : "Nothing suitable was found." +
          (found.seen ? " HolyArrs lists " + found.seen + " that cannot be offered here. See them on the title's page in HolyArrs." : ""));
        for (const o of found.offers) offers.append(offer(o));
      } catch (e) {
        say(e.message);
      }
      start.disabled = sent;
    });

    function offer({ r, at, same }) {
      const row = el("div", undefined, "offer");
      const info = [r.episode, r.source_name, r.size ? (r.size / 1e9).toFixed(1) + " GB" : "", r.seeders !== undefined ? r.seeders + " seeders" : ""];
      row.append(el("div", r.name), el("div", info.filter(Boolean).join(" · "), "small"));
      if (same) row.append(el("div", "Same name as the damaged copy, so it may be damaged too.", "small"));
      const pick = button("Use this one", () => {
        if (pick.disabled) return;
        pick.disabled = true;
        const confirm = button("Replace the damaged file with this", () => choose(r, at, confirm));
        buttons.push(confirm);
        row.append(confirm);
      });
      buttons.push(pick);
      row.append(pick);
      return row;
    }

    async function choose(r, offered, confirm) {
      if (sent || confirm.disabled) return;
      sent = true;
      for (const b of [start, ...buttons]) b.disabled = true;
      try {
        say("Checking the file again…");
        const at = await locate(file);
        if (busy(at.slot)) throw new Error("A download is already running for this file, so nothing was sent.");
        if (at.slot.id !== offered.slot.id || fileID(at.slot) !== fileID(offered.slot)) throw new Error("The file has changed since the search, so nothing was sent.");
        const got = await api("POST", "/api/v1/releases/" + r.id + "/choose", { slot_id: at.slot.id, force: true });
        if (got.not_sent) throw new Error("Your downloader did not get it: " + got.not_sent + ".");
        say([got.sending ? "HolyArrs is still sending it to your downloader. Check Downloads in HolyArrs." : "Sent to your downloader. The file stays listed until a later scan.", ...(got.warnings || [])].join(" "));
      } catch (e) {
        sent = false;
        start.disabled = false;
        offers.replaceChildren();
        say(e.message + " Press Find a new copy to try again.");
      }
    }

    const full = el("details"); // opens without script
    full.append(el("summary", file.short || "damaged"), el("div", file.reasons, "small"), el("div", file.paths[0], "small"));
    box.append(el("div", file.name, "name"), full, start, status, offers);
    return box;
  }

  const data = JSON.parse(document.getElementById("data").textContent);
  const list = document.getElementById("list");
  for (const note of data.notes || []) list.append(el("p", note, "card name"));
  for (const file of data.files) list.append(card(file));
  if (data.waiting) list.append(el("p", data.waiting + " damaged files are waiting to be checked again. They are listed here once that is done."));
  else if (!data.files.length) list.append(el("p", "No damaged files found."));
  if (data.more) list.append(el("p", "And " + data.more + " more, listed in report.txt."));
})();
