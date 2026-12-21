(() => {
  "use strict";

  const $ = (sel) => document.querySelector(sel);
  const $$ = (sel) => Array.from(document.querySelectorAll(sel));

  const state = {
    tab: "print",
    status: null,
    doc: null,
    currentPage: 1,
    pagesMode: "all",
    selectedPages: new Set(),
    orientation: "auto",
    scaling: "fit",
    jobPollTimer: null,
    unknownPollRetries: 0,
    scanSessionId: localStorage.getItem("scx3400_scan_sid") || null,
    scanPages: [],
    scanMode: "Color",
    scanRes: 300,
    scanArea: "A4",
    scanning: false,
    dragSrcId: null,
    previewBedW: 216,
    previewBedH: 297,
    crop: null, // normalized { x, y, w, h } in [0..1], or null for full area
  };

  // ==================== API Helper ====================

  async function api(url, opts = {}) {
    const res = await fetch(url, opts);
    const ct = res.headers.get("content-type") || "";
    const data = ct.includes("application/json") ? await res.json() : null;
    if (!res.ok) {
      throw new Error((data && data.error) || `Request failed (${res.status})`);
    }
    return data;
  }

  function formatBytes(bytes) {
    if (bytes < 1024) return `${bytes} B`;
    if (bytes < 1048576) return `${(bytes / 1024).toFixed(0)} KB`;
    return `${(bytes / 1048576).toFixed(1)} MB`;
  }

  // ==================== Tabs ====================

  function switchTab(tab) {
    state.tab = tab;
    $$(".mode-btn").forEach((btn) => {
      const active = btn.dataset.tab === tab;
      btn.classList.toggle("is-active", active);
      btn.setAttribute("aria-selected", String(active));
    });
    $("#panel-print").hidden = tab !== "print";
    $("#panel-scan").hidden = tab !== "scan";
    if (tab === "scan") {
      ensureScanSession();
    }
  }

  $$(".mode-btn").forEach((btn) => {
    btn.addEventListener("click", () => switchTab(btn.dataset.tab));
  });

  // ==================== Live Printer Status ====================

  async function refreshStatus(fresh = false) {
    try {
      const s = await api(`/api/status${fresh ? "?fresh=1" : ""}`);
      state.status = s;
      renderStatus(s);
    } catch (err) {
      renderStatus({
        online: false,
        state: "offline",
        state_label: "Server unreachable",
        message: err.message,
      });
    }
  }

  function renderStatus(s) {
    if (s.model) $("#printer-model").textContent = s.model.replace(/\s+Series$/i, "");
    if (s.ip) $("#printer-sub").textContent = s.ip;

    const led = $("#status-led");
    led.className = `led is-${s.state || "offline"}`;
    $("#status-label").textContent = s.state_label || "Unknown";

    const tonerMeter = $("#toner-meter");
    if (typeof s.toner_percent === "number") {
      tonerMeter.hidden = false;
      $("#toner-pct").textContent = `${s.toner_percent}%`;
      const fill = $("#toner-fill");
      fill.style.width = `${Math.max(0, Math.min(100, s.toner_percent))}%`;
      fill.classList.toggle("is-low", s.toner_percent <= 15);
    } else {
      tonerMeter.hidden = true;
    }

    const banner = $("#status-banner");
    if (s.message && (s.state === "offline" || s.state === "attention")) {
      banner.textContent = s.message;
      banner.className = `status-banner${s.state === "offline" ? " is-offline" : ""}`;
      banner.hidden = false;
    } else {
      banner.hidden = true;
    }

    updatePrintButton();
  }

  $("#status-refresh").addEventListener("click", () => {
    $("#status-label").textContent = "Checking…";
    refreshStatus(true);
  });

  // ==================== Printing: Upload & Preview ====================

  const dropzone = $("#dropzone");
  const fileInput = $("#file-input");

  function openFilePicker() {
    fileInput.value = "";
    fileInput.click();
  }

  dropzone.addEventListener("click", openFilePicker);
  dropzone.addEventListener("keydown", (e) => {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      openFilePicker();
    }
  });
  $("#btn-replace-file").addEventListener("click", openFilePicker);

  ["dragenter", "dragover"].forEach((ev) => {
    dropzone.addEventListener(ev, (e) => {
      e.preventDefault();
      dropzone.classList.add("is-dragover");
    });
  });
  ["dragleave", "drop"].forEach((ev) => {
    dropzone.addEventListener(ev, (e) => {
      e.preventDefault();
      dropzone.classList.remove("is-dragover");
    });
  });
  dropzone.addEventListener("drop", (e) => {
    const file = e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0];
    if (file) uploadFile(file);
  });

  // Also allow dropping anywhere on the preview area to replace the current document
  const previewWrap = $("#preview-wrap");
  previewWrap.addEventListener("dragover", (e) => e.preventDefault());
  previewWrap.addEventListener("drop", (e) => {
    e.preventDefault();
    const file = e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0];
    if (file) uploadFile(file);
  });

  fileInput.addEventListener("change", () => {
    if (fileInput.files && fileInput.files[0]) {
      uploadFile(fileInput.files[0]);
    }
  });

  function showPrintError(msg) {
    const el = $("#print-error");
    if (!msg) {
      el.hidden = true;
      el.textContent = "";
    } else {
      el.textContent = msg;
      el.hidden = false;
    }
  }

  async function uploadFile(file) {
    showPrintError("");
    const prevDocId = state.doc ? state.doc.id : null;
    const form = new FormData();
    form.append("file", file);

    $("#btn-print").disabled = true;
    $("#btn-print").textContent = "Uploading…";

    try {
      const meta = await api("/api/docs", { method: "POST", body: form });
      if (prevDocId) {
        fetch(`/api/docs/${prevDocId}`, { method: "DELETE" }).catch(() => {});
      }
      state.doc = meta;
      state.currentPage = 1;
      state.pagesMode = "all";
      state.selectedPages = new Set(
        Array.from({ length: meta.page_count }, (_, i) => i + 1)
      );
      setPagesMode("all");
      renderDocument();
    } catch (err) {
      showPrintError(err.message);
    } finally {
      updatePrintButton();
    }
  }

  $("#btn-clear-file").addEventListener("click", () => {
    if (state.doc) {
      fetch(`/api/docs/${state.doc.id}`, { method: "DELETE" }).catch(() => {});
    }
    state.doc = null;
    state.selectedPages.clear();
    previewWrap.hidden = true;
    dropzone.hidden = false;
    showPrintError("");
    updatePrintButton();
  });

  function renderDocument() {
    const doc = state.doc;
    if (!doc) return;

    dropzone.hidden = true;
    previewWrap.hidden = false;

    $("#doc-name").textContent = doc.filename;
    const pagesWord = doc.page_count === 1 ? "1 page" : `${doc.page_count} pages`;
    $("#doc-info").textContent = `${pagesWord} (${formatBytes(doc.size_bytes)})`;

    const multi = doc.page_count > 1;
    $("#page-nav").hidden = !multi;
    $("#thumb-strip").hidden = !multi;

    if (multi) {
      renderThumbStrip();
    }
    loadPreviewPage(state.currentPage);
    updateSheetVisual();
    updatePrintButton();
  }

  function loadPreviewPage(num) {
    const doc = state.doc;
    if (!doc) return;
    state.currentPage = Math.max(1, Math.min(doc.page_count, num));

    const img = $("#preview-img");
    const loading = $("#preview-loading");
    loading.hidden = false;
    img.onload = () => { loading.hidden = true; };
    img.onerror = () => { loading.hidden = true; };
    img.src = `/api/docs/${doc.id}/page/${state.currentPage}.png`;

    $("#page-counter").textContent = `Page ${state.currentPage} of ${doc.page_count}`;
    $("#btn-prev-page").disabled = state.currentPage <= 1;
    $("#btn-next-page").disabled = state.currentPage >= doc.page_count;

    const included = state.selectedPages.has(state.currentPage);
    const toggleBtn = $("#btn-toggle-page");
    toggleBtn.textContent = included ? "Included" : "Excluded";
    toggleBtn.className = `btn btn-sm ${included ? "btn-secondary" : "btn-ghost"}`;

    $$(".thumb-item").forEach((el) => {
      const p = Number(el.dataset.page);
      el.classList.toggle("is-current", p === state.currentPage);
      el.classList.toggle("is-selected", state.selectedPages.has(p));
    });
  }

  function renderThumbStrip() {
    const strip = $("#thumb-strip");
    strip.innerHTML = "";
    const doc = state.doc;
    if (!doc) return;

    // Show thumbnails up to 60 pages directly; larger PDFs still work via page nav & range input
    const limit = Math.min(doc.page_count, 60);
    for (let p = 1; p <= limit; p++) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "thumb-item";
      btn.dataset.page = String(p);
      btn.innerHTML = `<img loading="lazy" src="/api/docs/${doc.id}/thumb/${p}.png" alt="Page ${p}"><span class="thumb-num">${p}</span>`;
      btn.addEventListener("click", () => {
        if (state.currentPage === p && state.pagesMode === "custom") {
          togglePageIncluded(p);
        } else {
          loadPreviewPage(p);
        }
      });
      strip.appendChild(btn);
    }
  }

  function togglePageIncluded(p) {
    if (!state.doc) return;
    if (state.pagesMode !== "custom") {
      setPagesMode("custom");
    }
    if (state.selectedPages.has(p)) {
      if (state.selectedPages.size > 1) state.selectedPages.delete(p);
    } else {
      state.selectedPages.add(p);
    }
    syncPagesInputFromSet();
    loadPreviewPage(state.currentPage);
    updatePrintButton();
  }

  function syncPagesInputFromSet() {
    const sorted = Array.from(state.selectedPages).sort((a, b) => a - b);
    const ranges = [];
    for (let i = 0; i < sorted.length; i++) {
      let start = sorted[i];
      let end = start;
      while (i + 1 < sorted.length && sorted[i + 1] === end + 1) {
        end = sorted[++i];
      }
      ranges.push(start === end ? `${start}` : `${start}-${end}`);
    }
    $("#opt-pages").value = ranges.join(", ");
  }

  function parsePagesInput(text, total) {
    const cleaned = text.trim().toLowerCase();
    if (!cleaned || cleaned === "all") {
      return new Set(Array.from({ length: total }, (_, i) => i + 1));
    }
    const set = new Set();
    for (const part of cleaned.split(",")) {
      const p = part.trim();
      if (!p) continue;
      if (p.includes("-")) {
        const [a, b] = p.split("-").map((x) => Number(x.trim()));
        if (!Number.isInteger(a) || !Number.isInteger(b) || a < 1 || b > total || a > b) {
          return null;
        }
        for (let k = a; k <= b; k++) set.add(k);
      } else {
        const n = Number(p);
        if (!Number.isInteger(n) || n < 1 || n > total) return null;
        set.add(n);
      }
    }
    return set.size ? set : null;
  }

  $("#btn-prev-page").addEventListener("click", () => loadPreviewPage(state.currentPage - 1));
  $("#btn-next-page").addEventListener("click", () => loadPreviewPage(state.currentPage + 1));
  $("#btn-toggle-page").addEventListener("click", () => togglePageIncluded(state.currentPage));

  // ==================== Print Options ====================

  function setPagesMode(mode) {
    state.pagesMode = mode;
    $$("[data-pages-mode]").forEach((b) =>
      b.classList.toggle("is-active", b.dataset.pagesMode === mode)
    );
    const inp = $("#opt-pages");
    const hint = $("#pages-hint");
    if (mode === "all") {
      inp.hidden = true;
      hint.hidden = true;
      inp.value = "all";
      if (state.doc) {
        state.selectedPages = new Set(
          Array.from({ length: state.doc.page_count }, (_, i) => i + 1)
        );
        loadPreviewPage(state.currentPage);
      }
    } else {
      inp.hidden = false;
      hint.hidden = false;
      if (state.doc) syncPagesInputFromSet();
    }
    updatePrintButton();
  }

  $$("[data-pages-mode]").forEach((btn) => {
    btn.addEventListener("click", () => setPagesMode(btn.dataset.pagesMode));
  });

  $("#opt-pages").addEventListener("input", () => {
    if (!state.doc) return;
    const parsed = parsePagesInput($("#opt-pages").value, state.doc.page_count);
    if (parsed) {
      state.selectedPages = parsed;
      showPrintError("");
      loadPreviewPage(state.currentPage);
    } else {
      showPrintError(`Enter page numbers between 1 and ${state.doc.page_count} (for example: 1-3, 5).`);
    }
    updatePrintButton();
  });

  function wireSegGroup(containerId, key, onChange) {
    const el = $(containerId);
    el.querySelectorAll(".seg").forEach((btn) => {
      btn.addEventListener("click", () => {
        state[key] = btn.dataset.val;
        el.querySelectorAll(".seg").forEach((b) =>
          b.classList.toggle("is-active", b === btn)
        );
        if (onChange) onChange();
      });
    });
  }

  wireSegGroup("#opt-orientation", "orientation", updateSheetVisual);
  wireSegGroup("#opt-scaling", "scaling", updateSheetVisual);

  const copiesInput = $("#opt-copies");
  $("#copies-dec").addEventListener("click", () => {
    copiesInput.value = String(Math.max(1, (Number(copiesInput.value) || 1) - 1));
    updatePrintButton();
  });
  $("#copies-inc").addEventListener("click", () => {
    copiesInput.value = String(Math.min(99, (Number(copiesInput.value) || 1) + 1));
    updatePrintButton();
  });
  copiesInput.addEventListener("input", updatePrintButton);

  function updateSheetVisual() {
    const sheet = $("#paper-sheet");
    if (!sheet) return;
    let land = false;
    if (state.orientation === "landscape") {
      land = true;
    } else if (state.orientation === "auto" && state.doc) {
      land = state.doc.aspect > 1.05;
    }
    sheet.className = `paper-sheet ${land ? "is-landscape" : "is-portrait"} is-${state.scaling}`;
  }

  function updatePrintButton() {
    const btn = $("#btn-print");
    if (!state.doc) {
      btn.disabled = true;
      btn.textContent = "Print";
      return;
    }
    const copies = Math.max(1, Math.min(99, Number(copiesInput.value) || 1));
    const count = state.selectedPages.size;
    const offline = state.status && !state.status.print_ready;
    btn.disabled = count === 0 || Boolean(offline);
    if (offline) {
      btn.textContent = "Printer offline";
    } else {
      const pLabel = count === 1 ? "1 page" : `${count} pages`;
      btn.textContent = copies > 1 ? `Print ${pLabel} × ${copies}` : `Print ${pLabel}`;
    }
  }

  // ==================== Print Submission & Job Polling ====================

  $("#print-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    if (!state.doc) return;
    showPrintError("");

    const pagesSpec = state.pagesMode === "all" ? "all" : $("#opt-pages").value.trim();
    const copies = Math.max(1, Math.min(99, Number(copiesInput.value) || 1));

    const btn = $("#btn-print");
    btn.disabled = true;
    btn.textContent = "Sending to printer…";

    try {
      await api("/api/print", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          doc_id: state.doc.id,
          pages: pagesSpec,
          copies,
          scaling: state.scaling,
          orientation: state.orientation,
          paper: $("#opt-paper").value,
        }),
      });
      state.unknownPollRetries = 0;
      await pollJobs();
      startJobPolling();
      refreshStatus(true);
    } catch (err) {
      showPrintError(err.message);
    } finally {
      updatePrintButton();
    }
  });

  async function pollJobs() {
    try {
      const data = await api("/api/jobs");
      const jobs = data.jobs || [];
      renderJobs(jobs);
      const hasActive = jobs.some(
        (j) => j.state === "queued" || j.state === "processing"
      );
      const hasUnknown = jobs.some((j) => j.state === "unknown");
      if (hasActive) {
        state.unknownPollRetries = 0;
      } else if (hasUnknown && state.unknownPollRetries < 15) {
        state.unknownPollRetries += 1;
      } else if (state.jobPollTimer) {
        clearInterval(state.jobPollTimer);
        state.jobPollTimer = null;
        refreshStatus(true);
      }
    } catch {
      // ignore transient polling error and retry on next tick
    }
  }

  function startJobPolling() {
    if (state.jobPollTimer) return;
    state.jobPollTimer = setInterval(pollJobs, 2000);
  }

  function renderJobs(jobs) {
    const panel = $("#job-panel");
    const list = $("#job-list");
    if (!jobs.length) {
      panel.hidden = true;
      return;
    }
    panel.hidden = false;
    list.innerHTML = "";
    jobs.forEach((j) => {
      const row = document.createElement("div");
      row.className = "job-row";

      const badgeLabel = {
        queued: "Queued",
        processing: "Printing",
        completed: "Printed",
        error: "Error",
        canceled: "Canceled",
        unknown: "Unknown",
      }[j.state] || j.state;

      row.innerHTML = `
        <div class="job-top">
          <span class="job-file" title="${escapeHtml(j.filename || j.job_id)}">${escapeHtml(j.filename || j.job_id)}</span>
          <span class="job-badge is-${j.state}">${badgeLabel}</span>
        </div>
        <div class="job-sub">
          <span>${escapeHtml(j.status_text || "")}</span>
          ${j.can_cancel ? `<button type="button" class="btn btn-ghost btn-sm" data-cancel="${escapeHtml(j.job_id)}">Cancel</button>` : ""}
        </div>
      `;
      const cancelBtn = row.querySelector("[data-cancel]");
      if (cancelBtn) {
        cancelBtn.addEventListener("click", async () => {
          cancelBtn.disabled = true;
          try {
            await api(`/api/jobs/${encodeURIComponent(j.job_id)}/cancel`, { method: "POST" });
            await pollJobs();
          } catch (err) {
            showPrintError(err.message);
          }
        });
      }
      list.appendChild(row);
    });
  }

  // ==================== Scanning ====================

  wireSegGroup("#scan-mode", "scanMode");
  wireSegGroup("#scan-res", "scanRes", () => {
    state.scanRes = Number(state.scanRes);
  });
  wireSegGroup("#scan-area", "scanArea", () => {
    if (state.crop) {
      state.crop = null;
      renderCropOverlay();
    }
  });

  // ==================== Flatbed Preview & Drag-to-Crop ====================

  const cropStage = $("#crop-stage");
  const cropBox = $("#crop-box");
  let cropDrag = null;

  function renderCropOverlay() {
    const hint = $("#crop-area-hint");
    const readout = $("#crop-readout");
    const resetBtn = $("#btn-reset-crop");
    const scanBtn = $("#btn-scan");

    if (!state.crop) {
      cropBox.hidden = true;
      resetBtn.hidden = true;
      hint.hidden = true;
      readout.textContent = "Drag on preview to crop";
      if (!state.scanning) {
        scanBtn.textContent = state.scanPages.length ? "Scan next page" : "Scan page";
      }
      return;
    }

    const { x, y, w, h } = state.crop;
    cropBox.hidden = false;
    cropBox.style.left = `${x * 100}%`;
    cropBox.style.top = `${y * 100}%`;
    cropBox.style.width = `${w * 100}%`;
    cropBox.style.height = `${h * 100}%`;

    const wMM = Math.round(w * state.previewBedW);
    const hMM = Math.round(h * state.previewBedH);
    readout.textContent = `Crop ${wMM} × ${hMM} mm`;
    hint.textContent = `Using preview crop (${wMM} × ${hMM} mm). Click A4 or Full glass to reset.`;
    hint.hidden = false;
    resetBtn.hidden = false;
    if (!state.scanning) {
      scanBtn.textContent = "Scan selection";
    }
  }

  function normPt(e) {
    const rect = cropStage.getBoundingClientRect();
    return {
      x: Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width)),
      y: Math.max(0, Math.min(1, (e.clientY - rect.top) / rect.height)),
    };
  }

  cropStage.addEventListener("pointerdown", (e) => {
    if (state.scanning) return;
    e.preventDefault();
    cropStage.setPointerCapture(e.pointerId);
    const pt = normPt(e);
    const handle = e.target.dataset && e.target.dataset.handle;

    if (handle && state.crop) {
      cropDrag = { mode: handle, startPt: pt, orig: { ...state.crop } };
    } else if (e.target === cropBox && state.crop) {
      cropDrag = { mode: "move", startPt: pt, orig: { ...state.crop } };
    } else {
      cropDrag = { mode: "draw", startPt: pt };
      state.crop = { x: pt.x, y: pt.y, w: 0.01, h: 0.01 };
      renderCropOverlay();
    }
  });

  cropStage.addEventListener("pointermove", (e) => {
    if (!cropDrag) return;
    e.preventDefault();
    const pt = normPt(e);
    const minW = 12 / state.previewBedW;
    const minH = 12 / state.previewBedH;

    if (cropDrag.mode === "draw") {
      const x1 = Math.min(cropDrag.startPt.x, pt.x);
      const y1 = Math.min(cropDrag.startPt.y, pt.y);
      const x2 = Math.max(cropDrag.startPt.x, pt.x);
      const y2 = Math.max(cropDrag.startPt.y, pt.y);
      state.crop = { x: x1, y: y1, w: Math.max(minW, x2 - x1), h: Math.max(minH, y2 - y1) };
      if (state.crop.x + state.crop.w > 1) state.crop.w = 1 - state.crop.x;
      if (state.crop.y + state.crop.h > 1) state.crop.h = 1 - state.crop.y;
    } else if (cropDrag.mode === "move") {
      const dx = pt.x - cropDrag.startPt.x;
      const dy = pt.y - cropDrag.startPt.y;
      const nx = Math.max(0, Math.min(1 - cropDrag.orig.w, cropDrag.orig.x + dx));
      const ny = Math.max(0, Math.min(1 - cropDrag.orig.h, cropDrag.orig.y + dy));
      state.crop = { x: nx, y: ny, w: cropDrag.orig.w, h: cropDrag.orig.h };
    } else {
      let x1 = cropDrag.orig.x;
      let y1 = cropDrag.orig.y;
      let x2 = cropDrag.orig.x + cropDrag.orig.w;
      let y2 = cropDrag.orig.y + cropDrag.orig.h;
      if (cropDrag.mode.includes("w")) x1 = Math.min(pt.x, x2 - minW);
      if (cropDrag.mode.includes("e")) x2 = Math.max(pt.x, x1 + minW);
      if (cropDrag.mode.includes("n")) y1 = Math.min(pt.y, y2 - minH);
      if (cropDrag.mode.includes("s")) y2 = Math.max(pt.y, y1 + minH);
      state.crop = { x: Math.max(0, x1), y: Math.max(0, y1), w: Math.min(1, x2) - Math.max(0, x1), h: Math.min(1, y2) - Math.max(0, y1) };
    }
    renderCropOverlay();
  });

  cropStage.addEventListener("pointerup", () => {
    if (!cropDrag) return;
    // Clear accidental single-click tiny selection
    if (cropDrag.mode === "draw" && state.crop && (state.crop.w * state.previewBedW < 15 || state.crop.h * state.previewBedH < 15)) {
      state.crop = null;
      renderCropOverlay();
    }
    cropDrag = null;
  });

  $("#btn-reset-crop").addEventListener("click", () => {
    state.crop = null;
    renderCropOverlay();
  });

  $("#btn-close-preview").addEventListener("click", () => {
    $("#scan-preview-pane").hidden = true;
    state.crop = null;
    renderCropOverlay();
  });

  $("#btn-preview").addEventListener("click", async () => {
    if (state.scanning) return;
    showScanError("");
    state.scanning = true;

    const prevBtn = $("#btn-preview");
    const scanBtn = $("#btn-scan");
    prevBtn.disabled = true;
    scanBtn.disabled = true;
    prevBtn.textContent = "Previewing…";
    $("#scan-live-detail").textContent = "Quick flatbed preview (75 DPI)";
    $("#scan-progress").hidden = false;

    try {
      const res = await api("/api/scan/preview", { method: "POST" });
      state.previewBedW = res.width_mm || 216;
      state.previewBedH = res.height_mm || 297;
      $("#crop-img").src = res.url;
      $("#scan-preview-pane").hidden = false;
      state.crop = null;
      renderCropOverlay();
    } catch (err) {
      showScanError(err.message);
    } finally {
      state.scanning = false;
      $("#scan-progress").hidden = true;
      prevBtn.disabled = false;
      scanBtn.disabled = false;
      prevBtn.textContent = "Preview";
      renderCropOverlay();
      refreshStatus(true);
    }
  });

  function showScanError(msg) {
    const el = $("#scan-error");
    if (!msg) {
      el.hidden = true;
      el.textContent = "";
    } else {
      el.textContent = msg;
      el.hidden = false;
    }
  }

  async function ensureScanSession() {
    if (state.scanSessionId) {
      try {
        const sess = await api(`/api/scan/sessions/${state.scanSessionId}`);
        state.scanPages = sess.pages || [];
        renderScanDeck();
        return state.scanSessionId;
      } catch {
        state.scanSessionId = null;
        localStorage.removeItem("scx3400_scan_sid");
      }
    }
    const sess = await api("/api/scan/sessions", { method: "POST" });
    state.scanSessionId = sess.id;
    state.scanPages = sess.pages || [];
    localStorage.setItem("scx3400_scan_sid", sess.id);
    renderScanDeck();
    return sess.id;
  }

  $("#btn-scan").addEventListener("click", async () => {
    if (state.scanning) return;
    showScanError("");
    state.scanning = true;

    const btn = $("#btn-scan");
    const prevBtn = $("#btn-preview");
    btn.disabled = true;
    prevBtn.disabled = true;
    btn.textContent = "Scanning…";

    const modeName = { Color: "Colour", Gray: "Grayscale", Lineart: "B&W" }[state.scanMode] || state.scanMode;
    $("#scan-live-detail").textContent = `${state.scanRes} DPI, ${modeName}`;
    $("#scan-progress").hidden = false;

    try {
      const sid = await ensureScanSession();
      const payload = {
        mode: state.scanMode,
        resolution: Number(state.scanRes),
        area: state.scanArea,
      };
      if (state.crop) {
        payload.crop = {
          x: Number((state.crop.x * state.previewBedW).toFixed(1)),
          y: Number((state.crop.y * state.previewBedH).toFixed(1)),
          w: Number((state.crop.w * state.previewBedW).toFixed(1)),
          h: Number((state.crop.h * state.previewBedH).toFixed(1)),
        };
      }
      const res = await api(`/api/scan/sessions/${sid}/capture`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      state.scanPages = res.session.pages || [];
      renderScanDeck();
    } catch (err) {
      showScanError(err.message);
    } finally {
      state.scanning = false;
      $("#scan-progress").hidden = true;
      btn.disabled = false;
      prevBtn.disabled = false;
      renderCropOverlay();
      refreshStatus(true);
    }
  });

  $("#btn-clear-scans").addEventListener("click", async () => {
    if (!state.scanSessionId) return;
    await api(`/api/scan/sessions/${state.scanSessionId}`, { method: "DELETE" }).catch(() => {});
    state.scanSessionId = null;
    state.scanPages = [];
    localStorage.removeItem("scx3400_scan_sid");
    renderScanDeck();
  });

  function renderScanDeck() {
    const pages = state.scanPages;
    const count = pages.length;

    const pill = $("#scan-count-pill");
    pill.hidden = count === 0;
    pill.textContent = String(count);

    $("#btn-clear-scans").hidden = count === 0;
    $("#scan-empty").hidden = count > 0;
    $("#scan-grid").hidden = count === 0;
    $("#scan-export").hidden = count === 0;
    $("#scan-deck-info").textContent = count === 0
      ? "Flatbed ready"
      : (count === 1 ? "1 page scanned" : `${count} pages scanned`);

    if (!state.scanning) {
      $("#btn-scan").textContent = state.crop ? "Scan selection" : (count > 0 ? "Scan next page" : "Scan page");
    }

    if (count > 0 && state.scanSessionId) {
      const base = `/api/scan/sessions/${state.scanSessionId}/download`;
      $("#dl-pdf").href = `${base}?format=pdf`;
      $("#dl-png").href = `${base}?format=png`;
      $("#dl-jpg").href = `${base}?format=jpg`;
      $("#export-hint").textContent = count === 1
        ? "Exports a single PDF or image."
        : `PDF combines all ${count} pages in order. PNG/JPG downloads a ZIP archive.`;
    }

    const grid = $("#scan-grid");
    grid.innerHTML = "";

    pages.forEach((p, idx) => {
      const card = document.createElement("div");
      card.className = "scan-card";
      card.draggable = true;
      card.dataset.pid = p.id;

      const thumbUrl = `/api/scan/sessions/${state.scanSessionId}/pages/${p.id}/thumb?v=${p.rev}`;
      const fullUrl = `/api/scan/sessions/${state.scanSessionId}/pages/${p.id}/image?v=${p.rev}`;

      card.innerHTML = `
        <button type="button" class="scan-thumb-btn" title="Open full preview">
          <img src="${thumbUrl}" alt="Scanned page ${idx + 1}">
        </button>
        <div class="scan-card-foot">
          <div class="scan-card-meta">
            <strong>Page ${idx + 1}</strong>
            <span>${p.resolution} DPI</span>
          </div>
          <div class="scan-card-tools">
            <button type="button" class="icon-btn" data-act="left" title="Move earlier" aria-label="Move page left" ${idx === 0 ? "disabled" : ""}>←</button>
            <button type="button" class="icon-btn" data-act="rot-ccw" title="Rotate left" aria-label="Rotate left">↺</button>
            <button type="button" class="icon-btn" data-act="rot-cw" title="Rotate right" aria-label="Rotate right">↻</button>
            <button type="button" class="icon-btn" data-act="right" title="Move later" aria-label="Move page right" ${idx === count - 1 ? "disabled" : ""}>→</button>
            <button type="button" class="icon-btn is-danger" data-act="del" title="Remove page" aria-label="Remove page">✕</button>
          </div>
        </div>
      `;

      card.querySelector(".scan-thumb-btn").addEventListener("click", () => {
        openLightbox(`Page ${idx + 1}`, fullUrl, `${fullUrl}&download=1`);
      });

      card.querySelectorAll("[data-act]").forEach((btn) => {
        btn.addEventListener("click", () => handleScanPageAction(p.id, idx, btn.dataset.act));
      });

      // Desktop drag-and-drop reordering
      card.addEventListener("dragstart", () => {
        state.dragSrcId = p.id;
        card.classList.add("is-dragging");
      });
      card.addEventListener("dragend", () => {
        state.dragSrcId = null;
        card.classList.remove("is-dragging");
        $$(".scan-card").forEach((c) => c.classList.remove("is-dragover"));
      });
      card.addEventListener("dragover", (e) => {
        e.preventDefault();
        if (state.dragSrcId && state.dragSrcId !== p.id) {
          card.classList.add("is-dragover");
        }
      });
      card.addEventListener("dragleave", () => card.classList.remove("is-dragover"));
      card.addEventListener("drop", async (e) => {
        e.preventDefault();
        card.classList.remove("is-dragover");
        if (!state.dragSrcId || state.dragSrcId === p.id) return;
        const order = state.scanPages.map((x) => x.id);
        const from = order.indexOf(state.dragSrcId);
        const to = order.indexOf(p.id);
        if (from === -1 || to === -1) return;
        order.splice(to, 0, order.splice(from, 1)[0]);
        await persistScanOrder(order);
      });

      grid.appendChild(card);
    });
  }

  async function handleScanPageAction(pid, idx, act) {
    showScanError("");
    try {
      if (act === "rot-cw" || act === "rot-ccw") {
        const sess = await api(`/api/scan/sessions/${state.scanSessionId}/pages/${pid}/rotate`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ degrees: act === "rot-cw" ? 90 : -90 }),
        });
        state.scanPages = sess.pages;
        renderScanDeck();
      } else if (act === "left" && idx > 0) {
        const order = state.scanPages.map((x) => x.id);
        [order[idx - 1], order[idx]] = [order[idx], order[idx - 1]];
        await persistScanOrder(order);
      } else if (act === "right" && idx < state.scanPages.length - 1) {
        const order = state.scanPages.map((x) => x.id);
        [order[idx], order[idx + 1]] = [order[idx + 1], order[idx]];
        await persistScanOrder(order);
      } else if (act === "del") {
        const sess = await api(`/api/scan/sessions/${state.scanSessionId}/pages/${pid}`, {
          method: "DELETE",
        });
        state.scanPages = sess.pages;
        renderScanDeck();
      }
    } catch (err) {
      showScanError(err.message);
    }
  }

  async function persistScanOrder(order) {
    const sess = await api(`/api/scan/sessions/${state.scanSessionId}/reorder`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ order }),
    });
    state.scanPages = sess.pages;
    renderScanDeck();
  }

  // ==================== Lightbox ====================

  function openLightbox(title, imgUrl, dlUrl) {
    $("#lightbox-title").textContent = title;
    $("#lightbox-img").src = imgUrl;
    $("#lightbox-dl").href = dlUrl;
    $("#lightbox").hidden = false;
  }

  function closeLightbox() {
    $("#lightbox").hidden = true;
    $("#lightbox-img").src = "";
  }

  $("#lightbox-close").addEventListener("click", closeLightbox);
  $("#lightbox").addEventListener("click", (e) => {
    if (e.target === $("#lightbox") || e.target === $(".lightbox-stage")) {
      closeLightbox();
    }
  });
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && !$("#lightbox").hidden) closeLightbox();
  });

  function escapeHtml(s) {
    return String(s).replace(/[&<>"']/g, (c) => ({
      "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;",
    }[c]));
  }

  // ==================== Boot ====================

  refreshStatus(true);
  setInterval(() => refreshStatus(false), 15000);
  pollJobs();
  if (state.scanSessionId) {
    ensureScanSession().catch(() => {});
  }
})();
