// Runs app.js against a fake DOM and a fake HolyArrs bridge: node page_test.js app.js
"use strict";
const fs = require("fs");
const vm = require("vm");
const assert = require("assert");
const source = fs.readFileSync(process.argv[2], "utf8");

class El {
  constructor(tag) { this.tag = tag; this.children = []; this.text = ""; this.dataset = {}; this.style = {}; this.on = {}; this.disabled = false; }
  set textContent(v) { this.text = String(v); this.children = []; }
  get textContent() { return this.text + this.children.map((c) => c.textContent).join("\n"); }
  set innerHTML(v) { throw new Error("innerHTML used"); }
  append(...c) { this.children.push(...c); }
  replaceChildren(...c) { this.children = c; }
  addEventListener(n, f) { this.on[n] = f; }
  all(label) { return [...(this.tag === "button" && this.text === label ? [this] : []), ...this.children.flatMap((c) => c.all(label))]; }
}

const settle = async () => { for (let i = 0; i < 2000; i++) await new Promise((r) => setImmediate(r)); };

function page(files, routes, search = "?theme=dark", notes = null, waiting = 0) {
  const calls = [];
  const data = new El("script"); data.textContent = JSON.stringify({ files, more: 0, notes, waiting });
  const list = new El("div");
  const root = new El("html");
  const listeners = [];
  const parent = {
    postMessage(m, origin) {
      assert.strictEqual(origin, "*");
      calls.push(m);
      const key = m.method + " " + m.path.split("?")[0];
      let answer = routes[key];
      if (typeof answer === "function") answer = answer(m);
      if (answer === undefined) answer = [404, { error: "no route " + key }];
      setImmediate(() => send({ id: m.id, status: answer[0], body: answer[1] }));
    },
  };
  const send = (d, source = parent) => listeners.forEach((f) => f({ source, data: d }));
  const context = {
    window: { parent, addEventListener: (n, f) => listeners.push(f) },
    document: { documentElement: root, createElement: (t) => new El(t), getElementById: (id) => ({ data, list })[id] },
    location: { search }, URLSearchParams,
    // short waits run at once; the bridge's time limit never fires
    setTimeout: (f, ms) => { if (ms < 30000) setImmediate(f); },
  };
  vm.runInNewContext(source, context);
  const press = async (label, n = 0) => {
    const b = list.all(label)[n];
    assert.ok(b, "no button " + label + " in: " + list.textContent);
    b.on.click();
    await settle();
  };
  return { calls, list, root, send, press, parent, text: () => list.textContent, posts: () => calls.filter((c) => c.method === "POST") };
}

const film = { name: "Film (2020) <img>.mkv", paths: ["/real/movies/Film (2020)/Film (2020) <img>.mkv", "/media/movies/Film (2020)/Film (2020) <img>.mkv"],
  places: [{ folder: "movies", path: "Film (2020)/Film (2020) <img>.mkv" }], reasons: "cut <b>short</b>", size: 700 };
const refused = (code) => [{ effect: "pass", code: "x" }, { effect: "fail", code }];
const release = (id, seeders, extra) => ({ id, name: "Film.2020.R" + id, seeders, reasons: refused("better.good_enough_already"), ...extra });

const rel = "Film (2020)/Film (2020) <img>.mkv";

function movie(slot = {}, releases, extra = {}) {
  let polls = 0, searched = false;
  const title = { id: 5, kind: "movie", slots: [{ id: 9, version_id: 1, state: "in_library", file: { ID: 3, RelativePath: "" }, ...slot }] };
  return {
    "GET /api/v1/titles": [200, { titles: [{ id: 4, kind: "movie", name: "Another", year: 1999 }, { id: 5, kind: "movie", name: "Film", year: 2020 }] }],
    "GET /api/v1/titles/5": [200, title],
    "GET /api/v1/titles/5/copies": [200, { files: [{ ID: 3, VersionID: 1, RelativePath: rel, Size: 700 }] }],
    "POST /api/v1/titles/5/search": () => { searched = true; return [202, { job_ids: [1] }]; },
    "GET /api/v1/titles/5/releases": () => {
      if (!searched) return [200, { releases: [{ id: 1, name: "Film.2020.OLD", outcome: "chosen" }] }];
      if (++polls === 1) return [200, { releases: [], running_job_ids: [1] }];
      return [200, { releases: releases || [], running_job_ids: [] }];
    },
    ...extra,
  };
}

async function main() {
  const offered = [
    release(10, 3), release(11, 50, { name: "film 2020 old" }), release(12, 20),
    release(13, 999, { reasons: [...refused("better.good_enough_already"), { effect: "fail", code: "better.lower_step" }] }),
    release(14, 998, { state: "turned_down", reasons: [] }),
    release(15, 7), release(16, 1),
    release(17, 997, { slot_id: 8 }), release(18, 996, { turned_down_for: "S01E01" }),
    release(19, 995, { outcome: "refused", needs_force: true, reasons: null }),
  ];
  let p = page([film], movie({}, offered, { "POST /api/v1/releases/12/choose": [200, { warnings: ["careful"] }] }));
  await settle();
  assert.strictEqual(p.calls.length, 0, "the page acted by itself");
  assert.strictEqual(p.root.dataset.theme, "dark");
  p.send({ theme: "light" }, {});
  assert.strictEqual(p.root.dataset.theme, "dark", "a stranger changed the theme");
  p.send({ theme: "light" });
  assert.strictEqual(p.root.dataset.theme, "light");
  assert.ok(p.text().includes("Film (2020) <img>.mkv") && p.text().includes("cut <b>short</b>"));

  await p.press("Find a new copy");
  assert.deepStrictEqual({ ...p.posts()[0].body }, { slot_id: 9, choose: false });
  assert.strictEqual(p.posts()[0].path, "/api/v1/titles/5/search");
  assert.ok(p.calls.some((c) => c.path === "/api/v1/titles/5/releases?limit=500&slot_id=9"));
  assert.strictEqual(p.list.all("Use this one").length, 3, p.text());
  const names = p.text().match(/Film\.2020\.R\d+/g);
  assert.deepStrictEqual([...names], ["Film.2020.R12", "Film.2020.R15", "Film.2020.R10"]);
  assert.strictEqual(p.list.all("Replace the damaged file with this").length, 0);
  await p.press("Use this one");
  assert.strictEqual(p.posts().length, 1, "one press chose a release");
  await p.press("Replace the damaged file with this");
  assert.strictEqual(p.posts()[1].path, "/api/v1/releases/12/choose");
  assert.deepStrictEqual({ ...p.posts()[1].body }, { slot_id: 9, force: true });
  assert.ok(p.text().includes("Sent to your downloader") && p.text().includes("careful"), p.text());
  await p.press("Replace the damaged file with this");
  await p.press("Find a new copy");
  assert.strictEqual(p.posts().length, 2, "sent twice");

  // a release HolyArrs scores below zero is never offered, however many seeders it has
  p = page([film], movie({}, [release(23, 900, { points: -50 }), release(24, 2, { points: 0 }), release(25, 1, { points: 15 })]));
  await p.press("Find a new copy");
  assert.deepStrictEqual([...p.text().match(/Film\.2020\.R\d+/g)], ["Film.2020.R24", "Film.2020.R25"], p.text());

  // the damaged release itself comes last and is labelled
  p = page([film], movie({}, [release(11, 50, { name: "film 2020 old" }), release(12, 2)]));
  await p.press("Find a new copy");
  assert.ok(p.text().indexOf("Film.2020.R12") < p.text().indexOf("film 2020 old") && p.text().includes("Same name as the damaged copy"), p.text());

  // a second search hides the earlier pick, which must stay last and labelled
  await p.press("Find a new copy");
  assert.ok(p.text().indexOf("Film.2020.R12") < p.text().indexOf("film 2020 old") && p.text().includes("Same name as the damaged copy"), p.text());

  // a 4K copy with the same file name is told apart by its size
  const two = movie({}, [release(12, 2)]);
  const both = two["GET /api/v1/titles/5"][1], files = two["GET /api/v1/titles/5/copies"][1].files;
  both.slots.unshift({ ...both.slots[0], id: 7, version_id: 2, file: { ID: 4 } });
  files.unshift({ ID: 4, VersionID: 2, RelativePath: rel, Size: 900 });
  p = page([film], two);
  await p.press("Find a new copy");
  assert.strictEqual(p.posts()[0].body.slot_id, 9, "searched for the wrong version");

  // two copies that cannot be told apart are left alone
  files[0].Size = 700;
  p = page([film], two);
  await p.press("Find a new copy");
  assert.ok(p.text().includes("Two copies") && p.posts().length === 0, p.text());
  files[0].Size = 900;

  // the same name and size under two titles: which is damaged cannot be told
  const twins = movie({}, [release(12, 2)]);
  twins["GET /api/v1/titles"][1].titles.push({ id: 6, kind: "movie", name: "Film", year: 1996 });
  twins["GET /api/v1/titles/6/copies"] = [200, { files: [{ ID: 8, RelativePath: rel, Size: 700 }] }];
  p = page([film], twins);
  await p.press("Find a new copy");
  assert.ok(p.text().includes("Two copies") && p.posts().length === 0, p.text());

  // a film with no folder of its own, and a title whose folder drops the apostrophe
  for (const [path, name] of [["Film (2020).mkv", "Film"], ["Schindlers List (1993)/s.mkv", "Schindler's List"],
    ["Ame\u0301lie (2001)/a.mkv", "Am\u00e9lie"], ["Amelie (2001)/a.mkv", "Am\u00e9lie"], ["[REC] (2007)/r.mkv", "[REC]"]]) {
    const one = movie({}, [release(12, 2)], { "GET /api/v1/titles/5/copies": [200, { files: [{ ID: 3, RelativePath: path, Size: 700 }] }] });
    one["GET /api/v1/titles"][1].titles[1].name = name;
    p = page([{ ...film, places: [{ folder: "movies", path }] }], one);
    await p.press("Find a new copy");
    assert.strictEqual(p.posts().length, 1, path + ": " + p.text());
  }

  let q;
  // an unlisted copy in a subfolder is not the film HolyArrs has
  q = page([{ ...film, places: [{ folder: "movies", path: "Archive/" + rel }] }], movie({}, [release(12, 2)]));
  await q.press("Find a new copy");
  assert.ok(q.text().includes("not which of its slots") && q.posts().length === 0, q.text());

  // a release-style file name with no folder
  const up = movie({}, [release(12, 2)], { "GET /api/v1/titles/5/copies": [200, { files: [{ ID: 3, RelativePath: "Up.2009.1080p.BluRay.x264-GRP.mkv", Size: 700 }] }] });
  Object.assign(up["GET /api/v1/titles"][1].titles[1], { name: "Up", year: 2009 });
  q = page([{ ...film, places: [{ folder: "movies", path: "Up.2009.1080p.BluRay.x264-GRP.mkv" }] }], up);
  await q.press("Find a new copy");
  assert.strictEqual(q.posts().length, 1, q.text());

  // a film is only looked for in the movies folder
  q = page([{ ...film, places: [{ folder: "tv", path: rel }] }], movie({}, [release(12, 2)]));
  await q.press("Find a new copy");
  assert.strictEqual(q.posts().length, 0, "matched a film from another folder");

  // HolyArrs' own naming in a flat folder
  const flat = movie({}, [release(12, 2)], { "GET /api/v1/titles/5/copies": [200, { files: [{ ID: 3, RelativePath: "Up (2009) 1080p BluRay.mkv", Size: 700 }] }] });
  Object.assign(flat["GET /api/v1/titles"][1].titles[1], { name: "Up", year: 2009 });
  q = page([{ ...film, places: [{ folder: "movies", path: "Up (2009) 1080p BluRay.mkv" }] }], flat);
  await q.press("Find a new copy");
  assert.strictEqual(q.posts().length, 1, q.text());

  // however old the page, HolyArrs' record of the file must still be the judged one
  const judged = { ...film, modified: "1743163267792720533" };
  const facts = (inspection_modified, inspection_size = 700) => movie({}, [release(12, 2)], {
    "GET /api/v1/titles/5/copies": [200, { files: [{ ID: 3, RelativePath: rel, Size: 700, MediaInfo: { inspection_modified, inspection_size } }] }] });
  q = page([judged], facts("1743163267792720533"));
  await q.press("Find a new copy");
  assert.strictEqual(q.posts().length, 1, q.text());
  for (const changed of [facts("1743163267792720999"), facts("1743163267792720533", 701)]) {
    q = page([judged], changed);
    await q.press("Find a new copy");
    assert.ok(q.text().includes("has changed since it was checked") && q.posts().length === 0, q.text());
  }

  // the file was replaced between the offer and the press
  p = page([film], two);
  await p.press("Find a new copy");
  await p.press("Use this one");
  files[1].ID = 2;
  both.slots[1] = { ...both.slots[1], file: { ID: 2 } };
  const sentBefore = p.posts().length;
  await p.press("Replace the damaged file with this");
  assert.strictEqual(p.posts().length, sentBefore, "replaced a new copy");
  assert.ok(p.text().includes("has changed since"), p.text());

  const none = async (routes, want, file = film) => {
    const p = page([file], routes);
    await p.press("Find a new copy");
    assert.ok(p.text().includes(want), want + " not in: " + p.text());
    assert.strictEqual(p.list.all("Use this one").length, 0);
    assert.strictEqual(p.list.all("Find a new copy")[0].disabled, false);
    return p;
  };
  await none(movie({}, [release(13, 1, { reasons: refused("better.lower_step") })]), "Nothing suitable was found. HolyArrs lists 1 that cannot be offered here");
  q = await none(movie({}, []), "Nothing suitable was found.");
  assert.ok(!q.text().includes("HolyArrs lists"), q.text());
  q = await none(movie(), "No title in HolyArrs", { ...film, places: [{ folder: "movies", path: "Qqq (1950)/a.mkv" }] });
  assert.strictEqual(q.posts().length, 0);
  q = await none(movie(), "has changed since", { ...film, size: 1 }); // same path, another file
  assert.strictEqual(q.posts().length, 0);
  q = await none(movie(), "not which of its slots", { ...film, places: [{ folder: "movies", path: "Film (2020)/extras.mkv" }] });
  assert.strictEqual(q.posts().length, 0);
  for (const slot of [{ active_download_id: 3 }, { state: "downloading" }]) {
    q = await none(movie(slot, offered), "already running");
    assert.strictEqual(q.posts().length, 0);
  }
  await none({ "GET /api/v1/titles": [403, { error: "not allowed" }] }, "HolyArrs answered 403: not allowed");
  await none(movie({}, [], { "POST /api/v1/titles/5/search": [500, null] }), "HolyArrs answered 500");
  await none({ "GET /api/v1/titles": [0] }, "No answer");
  await none(movie({}, [], { "POST /api/v1/titles/5/search": [202, {}], "GET /api/v1/titles/5/releases": [200, { running_job_ids: [1] }] }), "still running");

  // a download that starts between the offer and the press, and a refused choice
  const slot = {};
  const routes = movie(slot, offered, { "POST /api/v1/releases/12/choose": [409, { error: "busy" }] });
  p = page([film], routes);
  await p.press("Find a new copy");
  await p.press("Use this one");
  await p.press("Replace the damaged file with this");
  assert.ok(p.text().includes("409: busy"), p.text());
  await p.press("Find a new copy");
  await p.press("Use this one");
  routes["GET /api/v1/titles/5"][1].slots[0].active_download_id = 7;
  const before = p.posts().length;
  await p.press("Replace the damaged file with this");
  assert.strictEqual(p.posts().length, before);
  assert.ok(p.text().includes("already running"), p.text());

  // HolyArrs took the choice, but the downloader did not get it, or has not yet
  for (const [answer, want, again] of [[{ warnings: [], not_sent: "the link leads nowhere" }, "did not get it: the link leads nowhere", true],
    [{ warnings: [], sending: true }, "still sending", false]]) {
    p = page([film], movie({}, [release(12, 2)], { "POST /api/v1/releases/12/choose": [200, answer] }));
    await p.press("Find a new copy");
    await p.press("Use this one");
    await p.press("Replace the damaged file with this");
    assert.ok(p.text().includes(want) && !p.text().includes("Sent to your downloader"), p.text());
    assert.strictEqual(p.list.all("Find a new copy")[0].disabled, !again);
  }

  // HolyArrs warns of every such replacement that the damaged copy was good enough; only the rest is shown
  const good = "the current file is already good enough", newer = "this Version already has a good enough copy; the new one will replace it";
  const enough = release(12, 2, { reasons: [{ effect: "fail", code: "better.good_enough_already", detail: good }] });
  for (const [warnings, want] of [
    [["sent although it failed: " + good, newer], ""],
    [undefined, ""],
    [["sent although it failed: " + good + "; the source is at its daily limit", newer], " HolyArrs also says: sent although it failed: the source is at its daily limit."],
    [["left out: S01E02", "the Release gate is skipped: this Title is not out yet."], " HolyArrs also says: left out: S01E02. the Release gate is skipped: this Title is not out yet."],
  ]) {
    p = page([film], movie({}, [enough], { "POST /api/v1/releases/12/choose": [200, { warnings }] }));
    await p.press("Find a new copy");
    await p.press("Use this one");
    await p.press("Replace the damaged file with this");
    const sent = "Sent to your downloader. The file stays listed until a later scan.";
    assert.ok(p.text().split("\n").includes(sent + want), sent + want + " not a line of: " + p.text());
  }

  // a list too big for the page arrives as success with no body
  await none({ ...movie(), "GET /api/v1/titles": [200, null] }, "too big for this page");
  const tooBig = (kind, titles) => (m) => [200, m.path.endsWith("?kind=" + kind) ? null : { titles }];
  await none({ ...movie(), "GET /api/v1/titles": tooBig("movie", [{ id: 6, kind: "show", name: "Film", year: 1990 }]), "GET /api/v1/titles/6/episodes": [200, { episodes: [] }] }, "too big for this page");

  // shows: found by name, confirmed by plugin_file; a file holding two episodes is left alone
  const ep = { name: "S01E01.mkv", paths: ["/media/tv/Show (US)/S01E01.mkv"], places: [{ folder: "tv", path: "Show (US)/S01E01.mkv" }], reasons: "holes", size: 5 };
  const at = { id: 21, version_id: 1, state: "in_library", file_id: 7, plugin_file: { folder: "tv", path: "Show (US)/S01E01.mkv" }, file: { RelativePath: "" } };
  const show = (episodes) => ({
    "GET /api/v1/titles": [200, { titles: [{ id: 8, kind: "show", name: "Show?", year: 1998 }] }],
    "GET /api/v1/titles/8/episodes": [200, { episodes }],
    "GET /api/v1/titles/8/releases": [200, { releases: [release(30, 1, { slot_id: 20, slot_ids: [20, 21], episode: "S01 (10 episodes)" })] }],
    "POST /api/v1/titles/8/search": [202, { job_ids: [2] }],
  });
  const episodes = [{ id: 1, slots: [{ id: 20 }] }, { id: 2, slots: [at] }];
  p = page([ep], { ...show(episodes), "GET /api/v1/titles": tooBig("movie", show([])["GET /api/v1/titles"][1].titles) });
  await p.press("Find a new copy");
  assert.strictEqual(p.list.all("Use this one").length, 1, "too many movies hid a show: " + p.text());
  p = page([ep], show(episodes));
  await p.press("Find a new copy");
  assert.deepStrictEqual({ ...p.posts()[0].body }, { slot_id: 21, choose: false });
  assert.strictEqual(p.list.all("Use this one").length, 1);
  assert.ok(p.text().includes("S01 (10 episodes)"), "a season pack is not named as one");
  q = await none(show([{ id: 2, slots: [{ ...at, file: { RelativePath: "", Size: 5, MediaInfo: { inspection_modified: "2" } } }] }]), "has changed since", { ...ep, modified: "1" });
  assert.strictEqual(q.posts().length, 0);
  // repaired under the same name since the page was drawn: another size
  q = await none(show([{ id: 2, slots: [{ ...at, file: { RelativePath: "", Size: 6 } }] }]), "has changed since", ep);
  assert.strictEqual(q.posts().length, 0);
  q = await none(show([{ id: 1, slots: [at] }, { id: 2, slots: [{ ...at, id: 22 }] }]), "more than one episode", ep);
  assert.strictEqual(q.posts().length, 0);

  // anyone but the owner is given no plugin_file, so an episode is matched by the title's copies
  const bare = { id: 21, version_id: 1, state: "in_library", file_id: 7 };
  const copy = { ID: 7, VersionID: 1, RelativePath: "Show (US)/S01E01.mkv", Size: 5 };
  const viewer = (eps, files) => ({ ...show(eps), "GET /api/v1/titles/8/copies": [200, { files }] });
  p = page([ep], viewer([{ id: 1, slots: [{ id: 20, file_id: 6 }] }, { id: 2, slots: [bare] }], [{ ...copy, ID: 6, RelativePath: "Show (US)/S01E02.mkv" }, copy]));
  await p.press("Find a new copy");
  assert.deepStrictEqual({ ...p.posts()[0]?.body }, { slot_id: 21, choose: false }, p.text());
  q = await none(viewer([{ id: 2, slots: [bare] }], [{ ...copy, Size: 6 }]), "has changed since", ep);
  assert.strictEqual(q.posts().length, 0);
  q = await none(viewer([{ id: 2, slots: [bare] }], [{ ...copy, RelativePath: "Show (US)/extras/S01E01.mkv" }]), "not which of its slots", ep);
  assert.strictEqual(q.posts().length, 0);
  q = await none(viewer([{ id: 1, slots: [bare] }, { id: 2, slots: [{ ...bare, id: 22 }] }], [copy]), "more than one episode", ep);
  assert.strictEqual(q.posts().length, 0);
  q = await none(viewer([{ id: 1, slots: [bare] }, { id: 2, slots: [{ ...bare, id: 22, file_id: 9 }] }], [copy, { ...copy, ID: 9, VersionID: 2 }]), "Two copies", ep);
  assert.strictEqual(q.posts().length, 0);

  p = page([], {}, "", ["Films cannot be replaced: wrong folder."]);
  assert.ok(p.text().includes("wrong folder"), p.text());

  p = page([], {}, "?theme=dark", null, 7);
  assert.ok(p.text().includes("7 damaged files are waiting") && !p.text().includes("No damaged files"), p.text());

  p = page([], {}, "");
  assert.ok(p.text().includes("No damaged files") && p.root.dataset.theme === "light");
}

// an unfinished run (a promise nobody settles) must not pass
let finished = false;
process.on("exit", (code) => { if (!finished && !code) { console.error("did not finish"); process.exitCode = 1; } });
main().then(() => { finished = true; }, (e) => { console.error(e); process.exit(1); });
