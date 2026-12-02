// xfer.js: sending files from this computer to the host, shared by the
// Files tab (its upload rows) and the Desktop tab (files dropped on or
// pasted into the picture; see docs/design/desktop-file-transfer.md).
// Every file is one files/upload request, so the limits are the Files
// tab's. Names from the host go to the DOM with textContent only.
'use strict';
(function () {
  const SD = window.SD;
  // A dropped folder is walked to at most this many files and folders,
  // this many levels deep; the rest is left out and the caller says so.
  const MAX_ENTRIES = 10000, MAX_DEPTH = 32;

  // uploadRow uploads file into the host folder dir as name, with a
  // progress row in list (labelled label, default name). It never
  // rejects: it resolves to {ok, name, path, renamed} or {ok: false,
  // code, message, error}.
  function uploadRow(list, o) {
    const f = o.file, name = o.name || f.name;
    return new Promise(resolve => {
      const li = document.createElement('li');
      const t = document.createElement('div'); SD.say(t, 'f.up.item', {name: o.label || name, size: SD.fmtSize(f.size)});
      const p = document.createElement('progress'); p.max = Math.max(1, f.size); p.value = 0;
      SD.sayAttr(p, 'aria-label', 'f.up.aria', {name: o.label || name});
      const s = document.createElement('div'); s.className = 'hint'; SD.say(s, 'f.up.running');
      li.append(t, p, s); list.appendChild(li);
      const xhr = new XMLHttpRequest();
      xhr.open('POST', SD.url('files/upload', {c: o.conn, dir: o.dir, name, overwrite: o.overwrite ? '1' : '0'}));
      const h = SD.headers();
      for (const k of Object.keys(h)) xhr.setRequestHeader(k, h[k]);
      xhr.setRequestHeader('Content-Type', 'application/octet-stream');
      xhr.upload.onprogress = ev => { p.value = ev.loaded; };
      xhr.onload = () => {
        let j = {}; try { j = JSON.parse(xhr.responseText); } catch (e) { /* ignore */ }
        if (xhr.status === 200) {
          p.value = p.max;
          if (j.renamed) SD.say(s, 'f.up.renamed', {name: j.name}); else SD.say(s, 'f.up.done');
          resolve({ok: true, name: j.name, path: j.path, renamed: !!j.renamed});
          return;
        }
        const er = j.error || {};
        if (er.code === 'feature_off' || er.code === 'host_refused') SD.say(s, 'f.up.refused', {msg: er.message || xhr.statusText});
        else SD.say(s, 'f.up.failed', {msg: er.code ? SD.errVar(er) : (er.message || xhr.statusText)});
        s.className = 'err';
        resolve({ok: false, code: er.code || '', message: er.message || xhr.statusText, error: er});
      };
      xhr.onerror = () => { SD.say(s, 'f.up.neterr'); s.className = 'err'; resolve({ok: false, code: 'network', message: ''}); };
      xhr.send(f);
    });
  }

  // snapshot takes what a drop or paste carries, while its event runs (a
  // DataTransfer is empty afterwards): the entries, which can be folders,
  // where the browser gives them for every item, else the plain files.
  function snapshot(dt) {
    const entries = [];
    for (const it of Array.from((dt && dt.items) || [])) {
      if (it.kind !== 'file') continue;
      entries.push(typeof it.webkitGetAsEntry === 'function' ? it.webkitGetAsEntry() : null);
    }
    const files = Array.from((dt && dt.files) || []);
    const useEntries = entries.length > 0 && entries.every(Boolean);
    return {entries: useEntries ? entries : null, files, count: useEntries ? entries.length : files.length};
  }

  const fileOf = en => new Promise((res, rej) => en.file(res, rej));
  async function readAll(dirEntry) {
    const r = dirEntry.createReader(), out = [];
    for (;;) {
      const batch = await new Promise((res, rej) => r.readEntries(res, rej));
      if (!batch.length) return out;
      out.push(...batch);
    }
  }

  // walk turns a snapshot into the files to send, each with the folders
  // above it (rel), and the folders to make, parents first; truncated
  // says the limits left something out.
  async function walk(snap) {
    const out = {files: [], dirs: [], truncated: false};
    if (!snap.entries) {
      for (const f of snap.files) out.files.push({file: f, rel: []});
      return out;
    }
    let n = 0;
    const visit = async (en, rel) => {
      if (n >= MAX_ENTRIES) { out.truncated = true; return; }
      n++;
      if (en.isFile) {
        try { out.files.push({file: await fileOf(en), rel}); } catch (e) { out.files.push({file: null, name: en.name, rel}); }
        return;
      }
      if (!en.isDirectory) return;
      if (rel.length >= MAX_DEPTH) { out.truncated = true; return; }
      const here = rel.concat(en.name);
      out.dirs.push(here);
      let kids = [];
      try { kids = await readAll(en); } catch (e) { /* an unreadable folder stays empty */ }
      for (const k of kids) await visit(k, here);
    };
    for (const en of snap.entries) await visit(en, []);
    return out;
  }

  // send makes the folders and uploads the files of a walk into the host
  // folder dir, with rows in list. A file never replaces one there: a
  // taken name gets " (1)" (the host's choice), a taken top folder name
  // " (2)" and so on. It stops at the first refusal of the file feature.
  // Resolves to {sent, failed, tops (the host paths of the top-level
  // files and folders), refused (the error, if refused)}.
  async function send(o) {
    const sep = o.sep || '/';
    const join = (d, n) => (d.endsWith('/') || d.endsWith('\\')) ? d + n : d + sep + n;
    const res = {sent: 0, failed: 0, tops: [], refused: null};
    const top = new Map(); // a top folder's name -> its path on the host
    const pathOf = rel => rel.slice(1).reduce(join, top.get(rel[0]));
    const refusal = e => e && (e.code === 'feature_off' || e.code === 'host_refused' || e.code === 'access_refused');
    for (const d of o.dirs) {
      try {
        if (d.length === 1) {
          for (let i = 1; ; i++) {
            const name = i === 1 ? d[0] : d[0] + ' (' + i + ')';
            try {
              await SD.json('POST', 'files/mkdir', {c: o.conn, path: join(o.dir, name)});
              top.set(d[0], join(o.dir, name)); res.tops.push(join(o.dir, name));
              break;
            } catch (e) { if (e.code !== 'exists' || i >= 99) throw e; }
          }
        } else if (top.has(d[0])) {
          await SD.json('POST', 'files/mkdir', {c: o.conn, path: pathOf(d)});
        }
      } catch (e) {
        if (refusal(e)) { res.refused = e; return res; }
        res.failed++;
      }
    }
    for (const f of o.files) {
      const label = f.rel.concat(f.file ? f.file.name : f.name).join('/');
      if (f.rel.length && !top.has(f.rel[0])) { res.failed++; continue; } // its folder could not be made
      if (!f.file) {
        const li = document.createElement('li'), s = document.createElement('div');
        s.className = 'err'; SD.say(s, 'f.up.failed', {msg: label});
        li.appendChild(s); o.list.appendChild(li); res.failed++;
        continue;
      }
      const r = await uploadRow(o.list, {conn: o.conn, dir: f.rel.length ? pathOf(f.rel) : o.dir, file: f.file, label});
      if (r.ok) {
        res.sent++;
        if (!f.rel.length) res.tops.push(r.path);
      } else if (r.code === 'feature_off') {
        res.refused = Object.assign(new Error(r.message), r.error, {code: r.code, message: r.message});
        return res;
      } else res.failed++;
    }
    return res;
  }

  SD.xfer = {uploadRow, snapshot, walk, send, MAX_ENTRIES, MAX_DEPTH};
})();
