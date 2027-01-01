// Small progressive enhancements; every page works without JS.
(function () {
  "use strict";

  // Connection tests / model listing: post the current (unsaved) settings form.
  document.addEventListener("click", async (e) => {
    const btn = e.target.closest("[data-test]");
    if (!btn) return;
    e.preventDefault();
    const form = btn.closest("form");
    const out = document.getElementById(btn.dataset.out);
    btn.disabled = true;
    out.className = "result";
    out.textContent = "Working…";
    const snapshot = () => new URLSearchParams(new FormData(form)).toString();
    const sent = snapshot();
    try {
      const res = await fetch(btn.dataset.test, { method: "POST", body: new FormData(form) });
      const j = await res.json();
      out.textContent = j.message;
      out.className = "result " + (j.ok ? "ok" : "bad");
      // "Use model maximums" answers with the limits to put in the form:
      // only if it's unchanged since they were asked for, as they're for the
      // model it named then and would overwrite anything typed since.
      if (j.limits && snapshot() !== sent) {
        out.textContent = "The form changed while its limits were being read, so they weren't filled in. Press the button again.";
        out.className = "result bad";
      } else if (j.limits) {
        for (const [name, v] of Object.entries(j.limits)) {
          const field = form.querySelector(`input[name="${name}"]`);
          if (field) field.value = v;
        }
      }
      const dl = btn.dataset.list && document.getElementById(btn.dataset.list);
      if (j.models && dl) {
        dl.replaceChildren(...j.models.map((m) => Object.assign(document.createElement("option"), { value: m })));
      }
    } catch (err) {
      out.textContent = String(err);
      out.className = "result bad";
    } finally {
      btn.disabled = false;
    }
  });

  // Switching provider fills in its default URL unless a custom one was
  // typed (each model form has its own pair). A ChatGPT plan model signs in
  // instead, so its key and address fields are hidden.
  document.addEventListener("change", (e) => {
    const provider = e.target.closest("select[data-provider]");
    const form = provider && provider.form;
    const base = form && form.querySelector("input[data-base]");
    if (!base) return;
    const chosen = provider.selectedOptions[0];
    const defaults = new Set([...provider.options].map((o) => o.dataset.base).filter(Boolean));
    const def = chosen.dataset.base;
    if (!base.value || defaults.has(base.value)) base.value = def || "";
    const signIn = "signin" in chosen.dataset;
    if (signIn) base.value = def || "";
    for (const el of form.querySelectorAll("[data-key-field]")) el.hidden = signIn;
    for (const el of form.querySelectorAll("[data-signin-note]")) el.hidden = !signIn;
  });

  // A slider shows its value as it moves (and at once: the browser may have
  // restored another one than the page was sent with).
  for (const slider of document.querySelectorAll("input[data-value-out]")) {
    const out = document.getElementById(slider.dataset.valueOut);
    const show = () => { out.textContent = slider.value; };
    slider.addEventListener("input", show);
    show();
  }

  // "Generate" fills a secret field with a random value and shows it, so it
  // can be copied into the GitHub App's settings before saving.
  document.addEventListener("click", (e) => {
    const btn = e.target.closest("[data-generate]");
    if (!btn) return;
    const field = document.getElementById(btn.dataset.generate);
    const bytes = crypto.getRandomValues(new Uint8Array(24));
    field.value = [...bytes].map((b) => b.toString(16).padStart(2, "0")).join("");
    field.type = "text";
    field.select();
  });

  // Confirmation for destructive forms, or destructive buttons in a form.
  document.addEventListener("submit", (e) => {
    const msg = (e.submitter && e.submitter.dataset.confirm) || e.target.dataset.confirm;
    if (msg && !confirm(msg)) e.preventDefault();
  });

  // Drag-and-drop upload: dropping a file anywhere on a page with a
  // [data-drop] form puts it in the form's file input and submits it.
  const dropForm = document.querySelector("form[data-drop]");
  if (dropForm) {
    const input = dropForm.querySelector('input[type="file"]');
    const status = dropForm.querySelector(".drop-status");
    const accept = (input.accept || "").split(",").map((s) => s.trim().toLowerCase()).filter(Boolean);
    const say = (msg, cls) => { if (status) { status.textContent = msg; status.className = "drop-status result " + (cls || ""); } };
    const hasFiles = (e) => e.dataTransfer && [...e.dataTransfer.types].includes("Files");
    let depth = 0; // dragenter/dragleave fire for every child element
    document.addEventListener("dragenter", (e) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      if (depth++ === 0) document.body.classList.add("dragging");
    });
    document.addEventListener("dragleave", (e) => {
      if (!hasFiles(e)) return;
      if (--depth <= 0) { depth = 0; document.body.classList.remove("dragging"); }
    });
    // Without this the browser opens or downloads the dropped file instead.
    document.addEventListener("dragover", (e) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = "copy";
    });
    document.addEventListener("drop", (e) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      depth = 0;
      document.body.classList.remove("dragging");
      const files = e.dataTransfer.files;
      if (files.length !== 1) {
        say(files.length ? "Drop one file at a time." : "That isn't a file. Zip the skill folder and drop the .zip.", "bad");
        return;
      }
      const name = files[0].name.toLowerCase();
      if (accept.length && !accept.some((ext) => name.endsWith(ext))) {
        say(`${files[0].name} isn't a ${accept.join(" or ")} file. Zip the skill folder and drop the .zip.`, "bad");
        return;
      }
      input.files = files;
      say(`Uploading ${files[0].name}…`);
      dropForm.requestSubmit(); // runs the data-confirm prompt like a normal submit
      if (!dropForm.dataset.submitting) say(""); // cancelled at the prompt
    });
    // On document, after the data-confirm listener, so a cancelled prompt is seen.
    document.addEventListener("submit", (e) => {
      if (e.target !== dropForm || e.defaultPrevented) return;
      dropForm.dataset.submitting = "1";
      dropForm.querySelector("button").disabled = true;
      if (input.files.length) say(`Uploading ${input.files[0].name}…`);
    });
  }

  // A PR page while the bot works on the PR: keep its progress card current,
  // and reload once the work is over so the page shows what it did. Nothing
  // polls once the PR is idle, and polling waits while the tab is hidden.
  const progress = document.getElementById("progress");
  if (progress && progress.dataset.poll) {
    // The card as the "pr-progress" template draws it, built from text only:
    // what the bot and the model name (a file, a step) is never parsed as HTML.
    const node = (tag, cls, text) => {
      const n = document.createElement(tag);
      n.className = cls;
      n.textContent = text;
      return n;
    };
    const draw = (v) => {
      progress.dataset.state = v.state;
      const dot = node("span", "dot", "");
      dot.setAttribute("aria-hidden", "true");
      const head = node("div", "head", "");
      head.append(dot, node("strong", "", v.label));
      if (v.detail && v.detail.length) head.append(" ", node("span", "muted", "· " + v.detail.join(" · ")));
      const parts = [head];
      if (v.cells && v.cells.length) {
        const track = node("ol", "track", "");
        track.setAttribute("aria-label", "Parts of the diff");
        v.cells.forEach((state, i) => {
          const cell = node("li", state, "");
          cell.title = `Part ${i + 1} of ${v.cells.length}`;
          track.append(cell);
        });
        parts.push(track);
      }
      if (v.doing) parts.push(node("p", "doing muted", "The model is " + v.doing));
      if (v.step) parts.push(node("p", "times muted", "This step " + v.step + (v.total ? " · running " + v.total : "")));
      progress.replaceChildren(...parts);
    };
    const wait = () => setTimeout(poll, 3000);
    const poll = async () => {
      if (document.hidden) return wait();
      try {
        const res = await fetch(progress.dataset.poll, { cache: "no-store", credentials: "same-origin" });
        // A session that ended in another tab redirects the poll to the sign-in
        // page: reload this page to sign in, not to draw that page's reply.
        if (res.redirected) return location.reload();
        if (res.ok) {
          const v = await res.json();
          if (v.state === "idle") return location.reload();
          draw(v);
        }
      } catch (_) {
        // The bot may be restarting: ask again.
      }
      wait();
    };
    wait();
  }

  // Tables with a data-sort name (unique on the page): a click on a heading sorts by its column, and
  // another reverses it. data-filter adds a box that narrows the rows. A
  // cell sorts by its data-v, or else its text. Both are kept for the tab,
  // as pages reload by themselves and after a form is sent.
  // (The review history is paged, so the server sorts that one.)
  const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });
  document.querySelectorAll("table[data-sort]").forEach((table) => {
    const body = table.tBodies[0];
    const rows = [...body.rows];
    const heads = [...table.tHead.rows[0].cells];
    if (rows.length < 2) return;
    const key = `table:${location.pathname}:${table.dataset.sort}`;
    let state = {};
    try { state = JSON.parse(sessionStorage.getItem(key)) || {}; } catch (_) { /* not available: start afresh */ }
    const save = () => { try { sessionStorage.setItem(key, JSON.stringify(state)); } catch (_) { /* not kept */ } };
    const value = (row, i) => {
      const cell = row.cells[i];
      const v = "v" in cell.dataset ? cell.dataset.v : cell.textContent.trim();
      return v === "—" ? "" : v;
    };
    const sort = () => {
      const i = heads.findIndex((th) => th.textContent === state.by);
      if (i < 0) return;
      heads.forEach((th, j) => (j === i ? th.setAttribute("aria-sort", state.desc ? "descending" : "ascending") : th.removeAttribute("aria-sort")));
      const sorted = rows.map((row) => [value(row, i), row]).sort(([a], [b]) => {
        if (!a || !b) return !a - !b; // nothing to sort by: last either way
        return state.desc ? collator.compare(b, a) : collator.compare(a, b);
      });
      body.append(...sorted.map(([, row]) => row));
    };
    heads.forEach((th, i) => {
      const label = th.textContent;
      if (!label || "nosort" in th.dataset) return;
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "sort";
      btn.textContent = label;
      btn.addEventListener("click", () => {
        // Numbers and times start with the highest, names with A.
        const first = rows.every((row) => /^(\d|$)/.test(value(row, i)));
        state.desc = state.by === label ? !state.desc : first;
        state.by = label;
        sort();
        save();
      });
      th.replaceChildren(btn);
    });
    sort();
    if (!table.dataset.filter) return;
    const box = document.createElement("input");
    box.type = "search";
    box.className = "table-filter";
    box.placeholder = table.dataset.filter + "…";
    box.setAttribute("aria-label", table.dataset.filter);
    box.value = state.filter || "";
    const count = document.createElement("span");
    count.className = "muted";
    count.setAttribute("role", "status");
    // Of a cell with buttons or a menu only the data-v is searched: every row
    // has their words.
    const texts = new Map(rows.map((row) => [row, [...row.cells].map((c) => (c.querySelector("form") ? c.dataset.v || "" : c.textContent)).join(" ").toLowerCase()]));
    const filter = () => {
      const words = box.value.toLowerCase().split(/\s+/).filter(Boolean);
      let shown = 0;
      for (const [row, text] of texts) {
        row.hidden = !words.every((w) => text.includes(w));
        if (!row.hidden) shown++;
      }
      count.textContent = words.length ? `${shown} of ${rows.length}` : "";
    };
    box.addEventListener("input", () => { state.filter = box.value; filter(); save(); });
    const bar = document.createElement("div");
    bar.className = "actions";
    bar.append(box, count);
    (table.closest(".table-scroll") || table).before(bar);
    filter();
  });

  // Dashboard auto-refresh (paused while the tab is hidden).
  const secs = Number(document.body.dataset.refresh || 0);
  if (secs > 0) {
    setInterval(() => { if (!document.hidden) location.reload(); }, secs * 1000);
  }
})();
