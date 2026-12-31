(() => {
  "use strict";

  // v2 起只认新的外观偏好键。旧版本没有主题设置，开发过程留下的旧键
  // 不应覆盖系统外观，因此首次升级后先清理一次旧键并跟随系统。
  const THEME_KEY = "kecang.theme.v2";
  const LEGACY_THEME_KEY = "kecang.theme";
  const THEME_CHOICES = ["system", "light", "dark"];
  const THEME_BG = { light: "#f4f3ee", dark: "#0d1412" };
  const byId = (id) => document.getElementById(id);
  const esc = (value) => String(value == null ? "" : value).replace(/[&<>"']/g, (char) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[char]));
  const collator = new Intl.Collator("zh-CN", { numeric: true, sensitivity: "base" });

  /* ---------- theme ----------
   * 本脚本在 <head> 中同步加载并立即执行主题预应用，早于样式表与首次绘制，
   * 因此深色偏好下不会先闪一帧白底。DOM 相关初始化统一放在 initApp()。 */

  const themeQuery = typeof window.matchMedia === "function" ? window.matchMedia("(prefers-color-scheme: dark)") : null;

  function readThemePreference() {
    try {
      window.localStorage.removeItem(LEGACY_THEME_KEY);
      const stored = window.localStorage.getItem(THEME_KEY);
      if (THEME_CHOICES.includes(stored)) return stored;
    } catch (_) {
      /* 存储被禁用时退回跟随系统 */
    }
    return "system";
  }

  let themePreference = readThemePreference();

  function resolvedTheme() {
    if (themePreference === "dark") return "dark";
    if (themePreference === "light") return "light";
    return themeQuery && themeQuery.matches ? "dark" : "light";
  }

  function applyTheme() {
    const theme = resolvedTheme();
    const root = document.documentElement;
    root.dataset.theme = theme;
    root.dataset.themePreference = themePreference;
    root.style.colorScheme = theme;
    root.style.backgroundColor = THEME_BG[theme];
    const group = byId("theme-switch");
    if (!group) return;
    const label = themePreference === "system" ? `跟随系统（当前${theme === "dark" ? "深色" : "浅色"}）` : theme === "dark" ? "深色" : "浅色";
    group.setAttribute("aria-label", `外观主题：${label}`);
    for (const button of group.querySelectorAll("[data-theme-choice]")) {
      button.setAttribute("aria-pressed", button.dataset.themeChoice === themePreference ? "true" : "false");
    }
  }

  function setThemePreference(value) {
    if (!THEME_CHOICES.includes(value)) return;
    themePreference = value;
    try {
      window.localStorage.setItem(THEME_KEY, value);
    } catch (_) {
      /* 存储不可用时本次会话内仍然生效 */
    }
    applyTheme();
  }

  function bindThemeMedia() {
    if (!themeQuery) return;
    const onChange = () => { if (themePreference === "system") applyTheme(); };
    if (typeof themeQuery.addEventListener === "function") themeQuery.addEventListener("change", onChange);
    else if (typeof themeQuery.addListener === "function") themeQuery.addListener(onChange);
  }

  applyTheme();
  // 页面从往返缓存恢复或重新变为可见时再次对齐系统外观，避免只初始化一次。
  window.addEventListener("pageshow", applyTheme);
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && themePreference === "system") applyTheme();
  });

  let catalog = { books: [], taxonomy: {} };
  let books = [];
  let taxonomy = {};
  let searchBlobs = new Map();
  const state = {
    stage: "",
    subject: "all",
    edition: "all",
    query: "",
    activeOnly: true,
    sort: "official",
  };
  const selected = new Map();
  let sessionPanelOpen = false;
  let auth = { logged_in: false, login: { status: "idle", message: "" } };
  let update = { current_version: "", status: "unchecked", message: "" };
  let updateBusy = false;
  let updateInstallStarting = false;
  let updateInstallPolling = false;
  let authEpoch = 0;
  let pollTimer = 0;
  let reauthPrompted = false;
  let loginBusy = false;
  let logoutBusy = false;
  let downloadBusy = false;
  let pendingDownloadEntries = null;
  let pendingDownloadTimer = 0;
  let batchFeedback = "";
  let toastTimer = 0;

  function safeHttpUrl(value) {
    try {
      const url = new URL(value);
      return url.protocol === "http:" || url.protocol === "https:" ? url.href : "";
    } catch (_) {
      return "";
    }
  }

  function parseDate(value) {
    if (!value) return null;
    const normalized = String(value).trim().replace(/([+-]\d{2})(\d{2})$/, "$1:$2");
    const date = new Date(normalized);
    return Number.isNaN(date.getTime()) ? null : date;
  }

  function dateParts(value, withTime) {
    const date = parseDate(value);
    if (!date) return null;
    const options = { timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit" };
    if (withTime) {
      options.hour = "2-digit";
      options.minute = "2-digit";
      options.hour12 = false;
    }
    return new Intl.DateTimeFormat("zh-CN", options).formatToParts(date).reduce((acc, part) => {
      acc[part.type] = part.value;
      return acc;
    }, {});
  }

  function formatDate(value) {
    if (!value) return "未标注";
    const p = dateParts(value, false);
    return p ? `${p.year}.${p.month}.${p.day}` : String(value);
  }

  function formatDateTime(value) {
    if (!value) return "未标注";
    const p = dateParts(value, true);
    return p ? `${p.year}.${p.month}.${p.day} ${p.hour}:${p.minute}` : String(value);
  }

  function formatSize(bytes) {
    const value = Number(bytes) || 0;
    if (value <= 0) return "大小未知";
    const units = ["B", "KB", "MB", "GB"];
    let size = value;
    let index = 0;
    while (size >= 1024 && index < units.length - 1) {
      size /= 1024;
      index += 1;
    }
    return `${size >= 100 ? size.toFixed(0) : size >= 10 ? size.toFixed(1) : size.toFixed(2)} ${units[index]}`;
  }

  function shortMD5(value) {
    const clean = String(value || "");
    if (!clean) return "";
    return clean.length > 16 ? `${clean.slice(0, 8)}…${clean.slice(-6)}` : clean;
  }

  function showToast(message) {
    const toast = byId("toast");
    toast.textContent = message;
    toast.hidden = false;
    window.clearTimeout(toastTimer);
    toastTimer = window.setTimeout(() => { toast.hidden = true; }, 3200);
  }

  function officialPageURL(id) {
    return `https://basic.smartedu.cn/tchMaterial/detail?contentType=assets_document&contentId=${encodeURIComponent(id)}&catalogType=tchMaterial&subCatalog=tchMaterial`;
  }

  function optionKey(bookId, version) {
    return `${bookId}\u0000${version}`;
  }

  function findBook(id) {
    return books.find((book) => book.id === id);
  }

  function findOption(book, version) {
    return (book.options || []).find((option) => option.key === version);
  }

  /* ---------- filters and classification ---------- */

  function availableStages() {
    const present = new Set(books.filter((book) => !state.activeOnly || book.active).map((book) => book.stage).filter(Boolean));
    const order = (taxonomy.stages || []).filter((stage) => present.has(stage));
    const extras = [...present].filter((stage) => !order.includes(stage)).sort(collator.compare);
    return [...order, ...extras];
  }

  function stageCount(stage) {
    return books.filter((book) => book.stage === stage && (!state.activeOnly || book.active)).length;
  }

  function valuesInStage(stage, field) {
    const values = new Set();
    for (const book of books) {
      if (book.stage !== stage) continue;
      if (state.activeOnly && !book.active) continue;
      if (book[field]) values.add(book[field]);
    }
    return values;
  }

  function orderedValues(stage, field) {
    const key = field === "subject" ? "stage_subjects" : "stage_editions";
    const present = valuesInStage(stage, field);
    const order = (taxonomy[key] && taxonomy[key][stage]) || [];
    const ordered = order.filter((value) => present.has(value));
    const extras = [...present].filter((value) => !ordered.includes(value)).sort(collator.compare);
    return [...ordered, ...extras];
  }

  function subjectCount(stage, subject) {
    return books.filter((book) => {
      if (book.stage !== stage || book.subject !== subject) return false;
      return !state.activeOnly || book.active;
    }).length;
  }

  function ensureStage() {
    const stages = availableStages();
    if (!stages.length) {
      state.stage = "";
      return;
    }
    if (!state.stage || !stages.includes(state.stage)) {
      state.stage = stages[0];
      state.subject = "all";
      state.edition = "all";
    }
  }

  function validateSelection() {
    ensureStage();
    if (!state.stage) {
      state.subject = "all";
      state.edition = "all";
      return;
    }
    if (state.subject !== "all" && !orderedValues(state.stage, "subject").includes(state.subject)) {
      state.subject = "all";
      state.edition = "all";
    }
    if (state.edition !== "all" && !orderedValues(state.stage, "edition").includes(state.edition)) {
      state.edition = "all";
    }
  }

  function initFilters() {
    ensureStage();
    if (!state.stage || state.subject !== "all" || state.edition !== "all") return;
    const firstSubject = orderedValues(state.stage, "subject").find((subject) => subject !== "未标注");
    if (!firstSubject) return;
    state.subject = firstSubject;
    const firstEdition = orderedValues(state.stage, "edition").find((edition) => edition !== "未标注" && books.some((book) => book.stage === state.stage && book.subject === state.subject && book.edition === edition && (!state.activeOnly || book.active)));
    if (firstEdition) state.edition = firstEdition;
  }

  function selectedFilterLabel() {
    return [state.stage || "全部学段", state.subject === "all" ? "全部学科" : valueLabel("subject", state.subject), state.edition === "all" ? "全部版本" : valueLabel("edition", state.edition)].join(" · ");
  }

  function clearSearch() {
    state.query = "";
    byId("search-input").value = "";
  }

  function valueLabel(field, value) {
    if (value !== "未标注") return value;
    return field === "subject" ? "学科未标注" : "版本未标注";
  }

  function compareOfficial(a, b) {
    const stages = taxonomy.stages || [];
    const stageRank = (stage) => { const index = stages.indexOf(stage); return index === -1 ? 999 : index; };
    if (stageRank(a.stage) !== stageRank(b.stage)) return stageRank(a.stage) - stageRank(b.stage);
    const rank = (stage, key, value) => {
      const list = (taxonomy[key] && taxonomy[key][stage]) || [];
      const index = list.indexOf(value);
      return index === -1 ? 9999 : index;
    };
    const subjectRank = rank(a.stage, "stage_subjects", a.subject) - rank(b.stage, "stage_subjects", b.subject);
    if (subjectRank !== 0) return subjectRank;
    const editionRank = rank(a.stage, "stage_editions", a.edition) - rank(b.stage, "stage_editions", b.edition);
    if (editionRank !== 0) return editionRank;
    return collator.compare(a.title, b.title);
  }

  function filteredBooks() {
    const terms = state.query.trim().toLowerCase().split(/\s+/).filter(Boolean);
    let result = books.filter((book) => {
      if (state.activeOnly && !book.active) return false;
      if (terms.length) {
        const blob = searchBlobs.get(book.id) || "";
        return terms.every((term) => blob.includes(term));
      }
      if (book.stage !== state.stage) return false;
      if (state.subject !== "all" && book.subject !== state.subject) return false;
      if (state.edition !== "all" && book.edition !== state.edition) return false;
      return true;
    });
    if (state.sort === "title") {
      result = result.slice().sort((a, b) => collator.compare(a.title, b.title));
    } else if (state.sort === "updated") {
      result = result.slice().sort((a, b) => (parseDate(b.upstream_updated_at)?.getTime() || 0) - (parseDate(a.upstream_updated_at)?.getTime() || 0) || collator.compare(a.title, b.title));
    } else {
      result = result.slice().sort(compareOfficial);
    }
    return result;
  }

  /* ---------- selection ---------- */

  function bookSelected(bookId) {
    for (const item of selected.values()) {
      if (item.bookId === bookId) return true;
    }
    return false;
  }

  function needsAuthCount() {
    let count = 0;
    for (const item of selected.values()) {
      if (!item.public) count += 1;
    }
    return count;
  }

  function clearSelection() {
    selected.clear();
    batchFeedback = "";
    renderBooks();
    renderSelectionPanel();
    setSelectionPanelOpen(false);
    updateBatchBar();
  }

  function syncSelectionDOM() {
    const list = byId("book-list");
    if (!list) return;
    for (const input of list.querySelectorAll("input[data-option]")) {
      const on = selected.has(optionKey(input.dataset.bookId, input.dataset.version));
      if (input.checked !== on) input.checked = on;
      const label = input.closest(".option-item");
      if (label) label.classList.toggle("is-selected", on);
    }
    for (const row of list.querySelectorAll(".book-row")) {
      row.classList.toggle("selected", bookSelected(row.dataset.id));
    }
  }

  function selectionItemHTML(entry) {
    const safeTitle = esc(entry.title || "未命名教材");
    const safeLabel = esc(entry.label || entry.version);
    const isPublic = Boolean(entry.public);
    const safeId = esc(entry.bookId);
    const safeVersion = esc(entry.version);
    return `<li class="selection-item" data-book-id="${safeId}" data-version="${safeVersion}">
      <span class="selection-item-main">
        <span class="selection-item-title" title="${safeTitle}">${safeTitle}</span>
        <span class="selection-item-meta">
          <span class="selection-item-version">${safeLabel}</span>
          <em class="option-badge ${isPublic ? "public" : "private"}">${isPublic ? "可直取" : "需登录"}</em>
        </span>
      </span>
      <button class="selection-remove" type="button" data-remove-selection data-book-id="${safeId}" data-version="${safeVersion}" aria-label="移除《${safeTitle}》${safeLabel}">移除</button>
    </li>`;
  }

  function renderSelectionPanel() {
    const list = byId("selection-list");
    if (!list) return;
    const entries = selectionEntries();
    const count = entries.length;
    byId("selection-panel-count").textContent = `共 ${count} 项`;
    list.innerHTML = entries.map(selectionItemHTML).join("");
    list.hidden = count === 0;
    byId("selection-empty").hidden = count !== 0;
  }

  function selectionEntries() {
    return [...selected.entries()].map(([key, item]) => ({ key, ...item }));
  }

  function setSelectionPanelOpen(open) {
    const panel = byId("selection-panel");
    const toggle = byId("batch-review");
    if (!panel || !toggle) return;
    const next = Boolean(open) && selected.size > 0;
    sessionPanelOpen = next;
    panel.hidden = !next;
    toggle.setAttribute("aria-expanded", next ? "true" : "false");
    toggle.classList.toggle("is-open", next);
    const label = toggle.querySelector(".batch-review-label");
    if (label) label.textContent = next ? "收起已选" : "查看已选";
  }

  function removeSelection(bookId, version, index) {
    if (!selected.delete(optionKey(bookId, version))) return;
    batchFeedback = "";
    syncSelectionDOM();
    renderSelectionPanel();
    updateBatchBar();
    const list = byId("selection-list");
    if (selected.size > 0 && list) {
      const buttons = list.querySelectorAll("[data-remove-selection]");
      const target = buttons[Math.min(Math.max(index, 0), buttons.length - 1)];
      if (target) {
        target.focus();
        return;
      }
    }
    const bar = byId("batch-bar");
    const fallback = bar && !bar.hidden ? byId("batch-review") : byId("search-input");
    if (fallback) fallback.focus();
  }

  function updateBatchBar() {
    const count = selected.size;
    const bar = byId("batch-bar");
    if (!bar) return;
    bar.hidden = count === 0;
    if (count === 0 && sessionPanelOpen) setSelectionPanelOpen(false);
    byId("selection-summary").textContent = `已选 ${count} 项`;
    byId("clear-selection").hidden = count === 0;
    byId("batch-count").textContent = `已选择 ${count} 项`;
    byId("batch-review-count").textContent = String(count);
    byId("selection-panel-count").textContent = `共 ${count} 项`;
    document.body.classList.toggle("has-selection", count > 0);
    const need = needsAuthCount();
    let note = "";
    if (need > 0) {
      if (auth.logged_in) note = `其中 ${need} 项需要登录，取回前会再次校验官方登录状态。`;
      else if (auth.check_failed) note = `其中 ${need} 项需要登录，但暂时无法验证登录状态。`;
      else note = `其中 ${need} 项需要登录；点击取回后会自动弹出二维码，登录成功即继续下载。`;
    } else if (count > 0) {
      note = "全部为公开版本，可直接从官方地址取回。";
    }
    byId("batch-note").textContent = batchFeedback || note;
    const button = byId("batch-download");
    if (!button) return;
    button.disabled = downloadBusy || count === 0;
    button.textContent = downloadBusy ? "正在取回…" : `取回所选（${count}）`;
  }

  /* ---------- catalog rendering ---------- */

  function renderStats() {
    const activeBooks = books.filter((book) => book.active);
    let options = 0;
    let publicOptions = 0;
    for (const book of activeBooks) {
      for (const option of book.options || []) {
        options += 1;
        if (option.public) publicOptions += 1;
      }
    }
    byId("stat-books").textContent = activeBooks.length.toLocaleString("zh-CN");
    byId("stat-options").textContent = options.toLocaleString("zh-CN");
    byId("stat-public").textContent = publicOptions.toLocaleString("zh-CN");
    byId("stat-auth").textContent = (options - publicOptions).toLocaleString("zh-CN");
    byId("footer-sync").textContent = `目录快照 ${formatDateTime(catalog.generated_at)}`;
  }

  function renderStages() {
    ensureStage();
    const root = byId("stage-list");
    root.innerHTML = availableStages().map((stage) => `<button class="stage-button" type="button" role="tab" data-stage="${esc(stage)}" aria-selected="${stage === state.stage}"><span>${esc(stage)}</span><small>${stageCount(stage).toLocaleString("zh-CN")}</small></button>`).join("");
    const activeButton = root.querySelector('[aria-selected="true"]');
    if (activeButton) root.scrollLeft = Math.max(0, activeButton.offsetLeft - (root.clientWidth - activeButton.offsetWidth) / 2);
  }

  function renderFacets() {
    const subjectRoot = byId("subject-chips");
    const editionRoot = byId("edition-chips");
    if (!state.stage) {
      subjectRoot.innerHTML = "";
      editionRoot.innerHTML = "";
      byId("subject-count").textContent = "";
      byId("edition-count").textContent = "";
      return;
    }
    const subjectTotal = books.filter((book) => book.stage === state.stage && (!state.activeOnly || book.active)).length;
    const subjects = orderedValues(state.stage, "subject");
    const subjectOptions = [`<button class="chip" type="button" data-subject="all" aria-pressed="${state.subject === "all"}">全部学科<small>${subjectTotal.toLocaleString("zh-CN")}</small></button>`];
    for (const subject of subjects) {
      subjectOptions.push(`<button class="chip" type="button" data-subject="${esc(subject)}" aria-pressed="${state.subject === subject}">${esc(valueLabel("subject", subject))}<small>${subjectCount(state.stage, subject).toLocaleString("zh-CN")}</small></button>`);
    }
    subjectRoot.innerHTML = subjectOptions.join("");

    let editions = orderedValues(state.stage, "edition");
    let editionTotal = 0;
    for (const book of books) {
      if (book.stage !== state.stage) continue;
      if (state.subject !== "all" && book.subject !== state.subject) continue;
      if (state.activeOnly && !book.active) continue;
      editionTotal += 1;
    }
    if (state.subject !== "all") {
      const present = new Set(books.filter((book) => {
        if (book.stage !== state.stage || book.subject !== state.subject) return false;
        return !state.activeOnly || book.active;
      }).map((book) => book.edition));
      const official = (taxonomy.stage_editions && taxonomy.stage_editions[state.stage]) || [];
      editions = [...official.filter((edition) => present.has(edition)), ...[...present].filter((edition) => !official.includes(edition)).sort(collator.compare)];
    }
    const editionOptions = [`<button class="chip" type="button" data-edition="all" aria-pressed="${state.edition === "all"}">全部版本<small>${editionTotal.toLocaleString("zh-CN")}</small></button>`];
    for (const edition of editions) {
      const count = books.filter((book) => {
        if (book.stage !== state.stage || book.edition !== edition) return false;
        if (state.subject !== "all" && book.subject !== state.subject) return false;
        return !state.activeOnly || book.active;
      }).length;
      editionOptions.push(`<button class="chip" type="button" data-edition="${esc(edition)}" aria-pressed="${state.edition === edition}">${esc(valueLabel("edition", edition))}<small>${count.toLocaleString("zh-CN")}</small></button>`);
    }
    editionRoot.innerHTML = editionOptions.join("");
    byId("subject-count").textContent = `${subjects.length} 项`;
    byId("edition-count").textContent = `${editions.length} 项`;
  }

  function buildSearchBlobs() {
    searchBlobs = new Map(books.map((book) => [book.id, [book.title, book.publisher, book.isbn, book.stage, book.grade, book.subject, book.edition, book.volume, book.id].join(" ").toLowerCase()]));
  }

  function optionHTML(book, option) {
    const key = optionKey(book.id, option.key);
    const isSelected = selected.has(key);
    const isPublic = Boolean(option.public);
    const meta = [formatSize(option.upstream_size)];
    if (option.upstream_md5) meta.push(`MD5 ${shortMD5(option.upstream_md5)}`);
    const when = option.upstream_updated_at || option.first_seen_at;
    if (when) meta.push(formatDate(when));
    return `<label class="option-item${isSelected ? " is-selected" : ""}" title="${esc(option.file_name || "")}">
      <input type="checkbox" data-option data-book-id="${esc(book.id)}" data-version="${esc(option.key)}" aria-label="选择《${esc(book.title)}》${esc(option.label)}"${isSelected ? " checked" : ""}>
      <span class="option-check" aria-hidden="true"></span>
      <span class="option-body">
        <span class="option-head"><strong>${esc(option.label)}</strong><em class="option-badge ${isPublic ? "public" : "private"}">${isPublic ? "可直取" : "需登录"}</em></span>
        <span class="option-meta">${esc(meta.join(" · "))}</span>
      </span>
    </label>`;
  }

  function rowHTML(book) {
    const cover = safeHttpUrl(book.cover_url);
    const pieces = [book.grade, book.volume].filter((value) => value && value !== "未标注");
    const options = (book.options || []).map((option) => optionHTML(book, option)).join("");
    const optionCount = (book.options || []).length;
    return `<article class="book-row local-row${bookSelected(book.id) ? " selected" : ""}" data-id="${esc(book.id)}">
      <div class="book-cover${cover ? "" : " no-cover"}">
        ${cover ? `<img src="${esc(cover)}" alt="${esc(book.title)} 封面" loading="lazy" referrerpolicy="no-referrer">` : ""}
        <span class="cover-fallback"><span>${esc(book.subject === "未标注" ? "教材" : book.subject)}</span><small>电子教材</small></span>
      </div>
      <div class="book-info">
        <button class="book-title" type="button" data-open-book="${esc(book.id)}">${esc(book.title)}</button>
        <div class="book-tags">
          ${pieces.length ? `<span>${esc(pieces.join(" · "))}</span>` : ""}
          ${!book.active ? `<span class="pending">已下架</span>` : ""}
        </div>
        <div class="book-meta">
          ${book.publisher && book.publisher !== "未标注" ? `<span>${esc(book.publisher)}</span>` : ""}
          ${book.isbn ? `<span>ISBN ${esc(book.isbn)}</span>` : ""}
          <span class="version-pill">${optionCount} 个版本</span>
        </div>
        <div class="book-links">
          <a class="row-link" href="${esc(officialPageURL(book.id))}" target="_blank" rel="noopener">官方页面 ↗</a>
          <button class="row-detail" type="button" data-open-book="${esc(book.id)}">版本详情 →</button>
        </div>
      </div>
      <div class="option-list" role="group" aria-label="选择《${esc(book.title)}》的版本">${options || `<p class="version-note">暂无可选版本。</p>`}</div>
    </article>`;
  }

  function renderBooks() {
    ensureStage();
    const list = byId("book-list");
    const empty = byId("empty-state");
    if (!books.length) {
      byId("result-heading").textContent = "目录还是空的";
      byId("result-summary").textContent = "请先运行一次元数据同步和补录。";
      list.innerHTML = "";
      empty.hidden = false;
      byId("empty-title").textContent = "还没有教材";
      byId("empty-text").textContent = "同步官方元数据后，这里会显示教材目录。";
      updateBatchBar();
      return;
    }
    const result = filteredBooks();
    const query = state.query.trim();
    byId("result-heading").textContent = query ? `全库搜索：“${query}”` : selectedFilterLabel();
    byId("result-summary").textContent = result.length
      ? `共 ${result.length.toLocaleString("zh-CN")} 本教材，已全部显示${query ? " · 搜索覆盖全部学段" : ""}${state.activeOnly ? "" : " · 含已下架"}`
      : "当前筛选下没有匹配的教材";
    list.innerHTML = result.map(rowHTML).join("");
    empty.hidden = result.length !== 0;
    if (!result.length) {
      byId("empty-title").textContent = "没有找到这本书";
      byId("empty-text").textContent = "试试减少关键词，或重选学段、学科与版本。";
    }
    updateBatchBar();
  }

  function versionDetailHTML(book, option) {
    const stateClass = option.public ? "current" : "";
    const publicText = option.public ? "可直取" : "需登录";
    const when = option.kind === "history" ? `对象时间 ${formatDateTime(option.upstream_updated_at)}` : `官方更新时间 ${formatDateTime(option.upstream_updated_at)}`;
    return `<div class="version-item ${stateClass}">
      <div>
        <p class="version-name"><mark>${publicText}</mark>${esc(option.label)}</p>
        <p class="version-id">${esc(option.file_name || "文件名未知")}</p>
        <p class="version-id">${esc(formatSize(option.upstream_size))} · MD5 ${esc(option.upstream_md5 || "未提供")} · ${esc(when)} · ${option.origin === "backfill" ? "历史补录" : option.kind === "history" ? "同步发现" : "官方当前版本"}</p>
      </div>
      <div class="version-actions">
        <span>${option.kind === "history" ? "历史快照" : "当前快照"}</span>
        <button class="version-take" type="button" data-take-book="${esc(book.id)}" data-take-version="${esc(option.key)}">取回此版本</button>
      </div>
    </div>`;
  }

  function detailHTML(book) {
    const cover = safeHttpUrl(book.cover_url);
    const current = (book.options || []).find((option) => option.key === "current");
    const field = (label, value, wide = false) => `<div class="detail-field${wide ? " wide" : ""}"><dt>${esc(label)}</dt><dd>${esc(value || "未标注")}</dd></div>`;
    const fields = [
      field("学段", book.stage), field("年级", book.grade),
      field("学科", book.subject), field("版本", book.edition),
      field("册次", book.volume), field("出版社", book.publisher),
      field("ISBN", book.isbn), field("官方资源类型", book.resource_type),
      field("官方标注大小", book.file_size ? formatSize(book.file_size) : "未标注"), field("官方 MD5（元数据）", book.md5 || "官方未提供"),
      field("官方更新时间", formatDateTime(book.upstream_updated_at)), field("首次收录", formatDateTime(book.first_seen_at)),
      field("最近变化", book.last_changed_at ? formatDateTime(book.last_changed_at) : "未标注"), field("版本数量", `${(book.options || []).length} 个可选版本`),
      field("资源 ID", book.id, true),
      field("当前官方文件名", current ? current.file_name : "暂无当前版本", true),
    ].join("");
    const versions = (book.options || []).map((option) => versionDetailHTML(book, option)).join("");
    return `<button class="dialog-close" id="detail-close" type="button" aria-label="关闭版本详情">×</button>
      <div class="detail-top">
        <div class="detail-cover${cover ? "" : " no-cover"}">${cover ? `<img src="${esc(cover)}" alt="${esc(book.title)} 封面" referrerpolicy="no-referrer">` : ""}<span class="cover-fallback"><span>${esc(book.subject)}</span><small>电子教材</small></span></div>
        <div>
          <span class="detail-badge${book.active ? " active" : ""}">${book.active ? "在架 · 本地取回" : "已下架 · 保留最后元数据"}</span>
          <h2 id="detail-title">${esc(book.title)}</h2>
          <p class="detail-path">${esc([book.stage, book.grade, book.subject, book.edition, book.volume].filter(Boolean).join(" · "))}</p>
        </div>
      </div>
      <dl class="detail-grid">${fields}</dl>
      <div class="detail-actions">
        <a class="button button-outline" href="${esc(officialPageURL(book.id))}" target="_blank" rel="noopener">查看官方页面（备选） ↗</a>
        <button class="button button-outline" type="button" data-copy-id="${esc(book.id)}">复制资源 ID</button>
      </div>
      <h3 class="detail-section-title">官方版本 <small>${(book.options || []).length} 个 · 点击“取回此版本”直接下载；未登录时扫码后会自动继续</small></h3>
      <div class="version-list">${versions || `<p class="version-note">暂无版本记录。</p>`}</div>
      <p class="version-note">历史版本可能已被官方替换或删除，是否仍能取回以官方返回为准。取回时文件直接从官方地址保存到本机，不经过仓库或第三方。</p>`;
  }

  function openBook(id) {
    const book = findBook(id);
    if (!book) return;
    byId("detail-content").innerHTML = detailHTML(book);
    const dialog = byId("detail-dialog");
    if (typeof dialog.showModal === "function") {
      if (!dialog.open) dialog.showModal();
    } else {
      dialog.setAttribute("open", "");
    }
  }

  /* ---------- account and official login ---------- */

  function setAvatarImage(image, fallback, url, guest) {
    const safe = safeHttpUrl(url);
    image.onerror = null;
    image.hidden = true;
    image.removeAttribute("src");
    fallback.textContent = guest ? "登" : "用";
    fallback.hidden = false;
    if (!safe) return;
    fallback.hidden = true;
    image.onerror = () => {
      image.hidden = true;
      fallback.textContent = guest ? "登" : "用";
      fallback.hidden = false;
    };
    image.src = safe;
    image.hidden = false;
  }

  function scheduleAuthPoll() {
    window.clearTimeout(pollTimer);
    pollTimer = 0;
    const status = auth.login && auth.login.status;
    if (["starting", "waiting", "scanned"].includes(status)) {
      pollTimer = window.setTimeout(() => { refreshAuth(); }, 1000);
    }
  }

  function renderGuestAuth() {
    const login = auth.login || { status: "idle", message: "" };
    const showQR = ["waiting", "scanned"].includes(login.status) && typeof login.qr === "string" && login.qr.startsWith("data:image/png;base64,");
    const qrBox = byId("qr-box");
    const qrImage = byId("qr-image");
    qrBox.hidden = !showQR;
    if (showQR) qrImage.src = login.qr;
    else qrImage.removeAttribute("src");
    byId("login-message").textContent = login.message || "点击下方按钮，获取官方登录二维码。";
    const warning = byId("auth-warning");
    warning.hidden = !auth.reauth_required && !auth.check_failed;
    warning.textContent = auth.reauth_required
      ? "官方登录已过期或已失效，旧凭据已从本机移除。请重新用官方 App 扫码登录后再取回历史版本。"
      : auth.check_failed
        ? "暂时无法验证登录状态，可能是网络波动；可以重新检查，或重新扫码登录。历史版本需确认登录后才能取回。"
        : "";
    const busy = ["starting", "waiting", "scanned"].includes(login.status);
    const button = byId("login-button");
    button.disabled = busy || loginBusy;
    button.textContent = busy
      ? (login.status === "scanned" ? "请在官方 App 中确认…" : login.status === "starting" ? "正在获取二维码…" : "等待扫码确认…")
      : (["error", "expired"].includes(login.status) ? "重新获取登录二维码" : "获取登录二维码");
    byId("retry-auth").disabled = loginBusy || logoutBusy;
  }

  function renderAuth() {
    const logged = Boolean(auth.logged_in && auth.user);
    const user = auth.user || {};
    const loginPurpose = byId("login-purpose");
    if (loginPurpose) loginPurpose.hidden = logged || !pendingDownloadEntries;
    const accountButton = byId("account-button");
    accountButton.classList.toggle("is-logged-in", logged);
    byId("account-name").textContent = "登录";
    byId("account-name").hidden = logged;
    accountButton.setAttribute("aria-label", logged ? "官方账号已登录，打开账户" : auth.reauth_required ? "官方登录已失效，打开重新扫码登录" : "登录官方账号");
    const guestIcon = byId("account-guest-icon");
    const headerAvatar = byId("account-avatar");
    const headerFallback = byId("account-avatar-fallback");
    byId("account-user").hidden = !logged;
    byId("account-guest").hidden = logged;
    if (logged) {
      guestIcon.toggleAttribute("hidden", true);
      guestIcon.style.display = "none";
      setAvatarImage(headerAvatar, headerFallback, user.avatar_url, false);
      setAvatarImage(byId("profile-avatar"), byId("profile-avatar-fallback"), user.avatar_url, false);
      const logoutButton = byId("logout-button");
      logoutButton.disabled = logoutBusy;
      logoutButton.textContent = logoutBusy ? "正在退出…" : "退出登录";
    } else {
      guestIcon.toggleAttribute("hidden", false);
      guestIcon.style.display = "";
      headerAvatar.hidden = true;
      headerAvatar.removeAttribute("src");
      headerFallback.hidden = true;
      renderGuestAuth();
    }
    updateBatchBar();
    scheduleAuthPoll();
  }

  async function refreshAuth(options = {}) {
    const epoch = ++authEpoch;
    try {
      const response = await fetch("/api/auth/status", { cache: "no-store", headers: { Accept: "application/json" } });
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      const data = await response.json();
      if (epoch !== authEpoch) return null;
      auth = data && typeof data === "object" ? data : { logged_in: false, login: { status: "idle", message: "" } };
      renderAuth();
      if (auth.logged_in) {
        reauthPrompted = false;
        schedulePendingDownloadResume();
      } else if (auth.reauth_required && !reauthPrompted) {
        reauthPrompted = true;
        batchFeedback = (auth.login && auth.login.message) || "官方登录已过期或已失效，请重新扫码登录。";
        updateBatchBar();
        if (!byId("account-dialog").open) openAccountDialog();
      }
      return auth;
    } catch (_) {
      if (epoch !== authEpoch) return null;
      if (options.showToast) showToast("无法连接本地服务，未能更新登录状态。");
      return null;
    }
  }

  async function startLogin() {
    if (loginBusy) return;
    loginBusy = true;
    batchFeedback = "";
    renderAuth();
    try {
      const response = await fetch("/api/login", { method: "POST", headers: { "Content-Type": "application/json", Accept: "application/json" } });
      let data = {};
      try { data = await response.json(); } catch (_) { /* handled below */ }
      if (response.ok || response.status === 409) {
        const login = data.login || data;
        if (login && typeof login === "object" && typeof login.status === "string") {
          auth = { ...auth, logged_in: false, user: undefined, login };
        } else {
          auth = { ...auth, login: { status: "error", message: "官方登录服务返回了无法识别的响应。" } };
        }
      } else {
        auth = { ...auth, login: { status: "error", message: data.error || `无法获取登录二维码（HTTP ${response.status}）` } };
      }
    } catch (_) {
      auth = { ...auth, login: { status: "error", message: "无法连接本地服务，请确认应用仍在运行。" } };
    } finally {
      loginBusy = false;
      renderAuth();
      updateBatchBar();
    }
  }

  /* ---------- release updates ---------- */

  function setUpdateLink(element, url, text) {
    const safe = safeHttpUrl(url);
    if (!safe) {
      element.hidden = true;
      element.removeAttribute("href");
      return;
    }
    element.href = safe;
    element.textContent = text;
    element.hidden = false;
  }

  function appendUpdateInline(root, text) {
    const pattern = /\*\*([^*]+)\*\*|`([^`]+)`/g;
    let last = 0;
    let match;
    while ((match = pattern.exec(text))) {
      if (match.index > last) root.append(text.slice(last, match.index));
      if (match[1] !== undefined) {
        const strong = document.createElement("strong");
        strong.textContent = match[1];
        root.append(strong);
      } else {
        const code = document.createElement("code");
        code.textContent = match[2];
        root.append(code);
      }
      last = pattern.lastIndex;
    }
    if (last < text.length) root.append(text.slice(last));
  }

  function renderUpdateNotes(notes) {
    const root = byId("update-notes");
    root.textContent = "";
    let wrote = false;
    for (const raw of String(notes || "").replace(/\r\n?/g, "\n").split("\n")) {
      const line = raw.trim();
      if (!line || /^```/.test(line)) continue;
      const heading = /^#{1,6}\s+(.+?)\s*#*\s*$/.exec(line);
      const bullet = /^[-*+]\s+(.+)$/.exec(line);
      const block = document.createElement("div");
      if (heading) {
        block.className = "update-notes-heading";
        appendUpdateInline(block, heading[1]);
      } else if (bullet) {
        block.className = "update-notes-item";
        block.append("• ");
        appendUpdateInline(block, bullet[1]);
      } else {
        block.className = "update-notes-line";
        appendUpdateInline(block, line);
      }
      root.append(block);
      wrote = true;
    }
    if (!wrote) root.textContent = "这个版本没有附带额外更新说明，可打开发布页查看。";
  }

  function updateInstallIsActive(state = update.install_state) {
    return ["downloading", "verifying", "installing", "restarting"].includes(state || "");
  }

  function updateAssetDigest() {
    return /^[a-f0-9]{64}$/i.test(update.asset_sha256 || "") ? update.asset_sha256 : "";
  }

  function updateCanInstall() {
    return !updateBusy && update.status === "available" && Boolean(update.available) &&
      update.can_install === true && Boolean(safeHttpUrl(update.download_url)) && Boolean(updateAssetDigest());
  }

  function updateInstallErrorMessage() {
    let message = (update.install_message || "安装没有完成").trim();
    if (!/[。！？.!?]$/.test(message)) message += "。";
    return message;
  }

  function renderUpdate() {
    const current = update.current_version || "dev";
    const latest = update.latest_version || "";
    const available = !updateBusy && update.status === "available" && Boolean(update.available);
    const installState = update.install_state || "";
    const activeInstall = updateInstallIsActive(installState);
    const installFailed = installState === "error";
    const installing = activeInstall || updateInstallStarting;
    const canInstall = available && updateCanInstall();
    const digest = updateAssetDigest();

    byId("footer-version").textContent = `课藏 ${current === "dev" ? "开发版" : "v" + current.replace(/^v/i, "")}`;
    const checkButton = byId("update-check-button");
    checkButton.disabled = updateBusy || installing;
    checkButton.textContent = updateBusy ? "正在检查更新…" : installing ? "正在更新课藏…" : update.status === "error" ? "检查更新（上次失败）" : "检查更新";
    checkButton.setAttribute("aria-busy", updateBusy || installing ? "true" : "false");

    const banner = byId("update-banner");
    banner.hidden = !available;
    if (available) {
      let title = `发现新版本 ${latest}`;
      let text = `当前 ${current}${update.stale ? "；本次刷新失败，沿用上次检查结果" : ""}。${canInstall ? "可查看更新说明，一键下载、校验、替换并自动重启。" : "可查看更新说明并手动下载本机版本。"}`;
      let action = "查看更新";
      if (updateInstallStarting) {
        title = `正在准备更新到 ${latest}`;
        text = `当前 ${current}。正在启动安装程序，请保持课藏运行。`;
        action = "查看进度";
      } else if (activeInstall) {
        title = installState === "restarting" ? `正在重启到 ${latest}` : `正在更新到 ${latest}`;
        text = `当前 ${current}。${update.install_message || "课藏会自动完成下载、校验和替换，请保持程序运行。"}`;
        action = "查看进度";
      } else if (installFailed) {
        title = `更新未完成，当前仍为 ${current}`;
        text = update.install_message || "安装没有完成，旧版本仍可使用。可重试或手动下载。";
        action = "查看详情";
      }
      byId("update-banner-title").textContent = title;
      byId("update-banner-text").textContent = text;
      byId("update-banner-button-label").textContent = action;
    }

    const dialog = byId("update-dialog");
    if (!dialog) return;
    let dialogTitle = "版本更新";
    let summary = "尚未检查更新。";
    if (updateBusy) {
      summary = "正在向 GitHub 查询最新正式版…不会上传课藏凭据、登录状态、下载记录或教材数据。";
    } else if (available) {
      if (updateInstallStarting) {
        dialogTitle = "正在准备更新";
        summary = `课藏 ${current} 正在准备安装 ${latest}。请保持程序运行；下载、校验、替换与重启都由课藏完成。`;
      } else if (activeInstall) {
        dialogTitle = installState === "restarting" ? "正在重启课藏" : "正在更新课藏";
        summary = installState === "restarting"
          ? `新版本 ${latest} 已写入磁盘，课藏正在重启。本页会在新版本就绪后自动恢复，登录态、目录缓存、设置和已下载的教材都会保留。`
          : `课藏 ${current} 正在升级到 ${latest}。课藏会自动下载并核对安装包、替换程序并重启，请保持运行；校验不通过不会替换当前程序。`;
      } else if (installFailed) {
        dialogTitle = "更新未完成";
        summary = `课藏 ${current} 升级到 ${latest} 没有完成。${updateInstallErrorMessage()}可重试安装或手动下载。`;
      } else if (canInstall) {
        dialogTitle = "发现新版本";
        summary = `课藏 ${current} 可以升级到 ${latest}。下载、SHA-256 校验、安全解压、替换与自动重启均由课藏完成，不会上传登录凭据、目录缓存或教材。${update.stale ? "本次刷新失败，以下沿用上次成功检查的结果。" : ""}`;
      } else {
        dialogTitle = "发现新版本";
        summary = `课藏 ${current} 可以升级到 ${latest}，但这个发布没有为当前平台提供可由课藏自动校验的安装包，需要手动下载。${update.stale ? "本次刷新失败，以下沿用上次成功检查的结果。" : ""}`;
      }
    } else if (update.status === "current") {
      summary = `已是最新版本（${latest || current}）。更新检查不会上传课藏凭据、登录状态或本地教材数据。`;
    } else if (update.status === "development") {
      summary = update.message || "当前是开发版或版本号无法识别，无法自动判断更新；可查看最新正式版。";
    } else if (update.status === "disabled") {
      summary = update.message || "此构建关闭了更新检查。";
    } else if (update.status === "error") {
      summary = `${update.message || "暂时无法检查更新。"}这不影响教材目录、扫码登录与下载。`;
    }
    byId("update-title").textContent = dialogTitle;
    byId("update-summary").textContent = summary;
    byId("update-available").hidden = !available;

    const download = byId("update-download");
    const release = byId("update-release");
    const checksum = byId("update-checksum");
    const install = byId("update-install");
    const retry = byId("update-retry");
    if (available) {
      byId("update-current").textContent = `当前 ${current}`;
      byId("update-latest").textContent = `最新 ${latest}`;
      renderUpdateNotes(update.release_notes);
      const metaParts = [];
      if (update.published_at) metaParts.push(`发布时间：${formatDateTime(update.published_at)}`);
      if (update.checked_at) metaParts.push(`检查时间：${formatDateTime(update.checked_at)}`);
      byId("update-meta").textContent = metaParts.join(" · ");
      byId("update-meta").hidden = metaParts.length === 0;
    } else {
      byId("update-notes").textContent = "";
      byId("update-meta").textContent = "";
      byId("update-meta").hidden = true;
    }

    install.hidden = !canInstall;
    if (canInstall) {
      install.disabled = installing;
      install.textContent = updateInstallStarting ? "正在准备安装…"
        : installState === "restarting" ? "正在重启…"
          : activeInstall ? "正在更新…"
            : installFailed ? "重试安装" : "下载并安装更新";
      install.setAttribute("aria-busy", installing ? "true" : "false");
    } else {
      install.disabled = false;
      install.removeAttribute("aria-busy");
    }
    const showManual = available && Boolean(update.download_url) && (!canInstall || installFailed);
    if (showManual) setUpdateLink(download, update.download_url, "手动下载压缩包");
    else { download.hidden = true; download.removeAttribute("href"); }
    if (!updateBusy && ["available", "current", "development"].includes(update.status)) setUpdateLink(release, update.release_url, "打开发布页");
    else { release.hidden = true; release.removeAttribute("href"); }
    if (available) setUpdateLink(checksum, update.checksum_url, "校验文件");
    else { checksum.hidden = true; checksum.removeAttribute("href"); }

    const integrity = byId("update-integrity");
    integrity.textContent = "";
    if (available) {
      if (digest || update.checksum_url) {
        integrity.append("发布资产 SHA-256：");
        if (digest) {
          const code = document.createElement("code");
          code.textContent = digest;
          integrity.append(code);
        }
        if (digest && update.checksum_url) integrity.append(canInstall ? "；由课藏安装时自动比对，发布页另附 SHA256SUMS.txt。" : "；发布页另附 SHA256SUMS.txt 可供核对。");
        else if (digest) integrity.append(canInstall ? "；安装时自动比对，校验不通过不会替换当前程序。" : "。下载后请用系统工具核对压缩包。");
        else integrity.append("此版本在发布页提供 SHA256SUMS.txt，下载后可核对压缩包。");
        integrity.hidden = false;
      } else {
        integrity.textContent = "此版本没有提供发布资产指纹；请只从项目 GitHub 发布页下载，并自行确认文件来源。";
        integrity.hidden = false;
      }
    } else {
      integrity.hidden = true;
    }

    const progressBox = byId("update-progress");
    const progressTitle = byId("update-progress-title");
    const progressPercent = byId("update-progress-percent");
    const progressTrack = byId("update-progress-track");
    const progressFill = byId("update-progress-fill");
    const progressMessage = byId("update-progress-message");
    const showProgress = available && installing && canInstall;
    progressBox.hidden = !showProgress;
    progressBox.classList.remove("is-indeterminate");
    progressTrack.classList.remove("is-indeterminate");
    if (showProgress) {
      const effectiveState = updateInstallStarting ? "downloading" : installState;
      let progress = Number(update.install_progress);
      if (!Number.isFinite(progress)) progress = 0;
      progress = Math.max(0, Math.min(100, progress));
      if (effectiveState !== "downloading") progress = 100;
      const indeterminate = effectiveState === "downloading" && progress <= 0;
      const titles = { downloading: "正在下载更新包", verifying: "正在核对并解压", installing: "正在替换程序", restarting: "正在重启课藏" };
      progressTitle.textContent = updateInstallStarting ? "正在准备安装" : titles[effectiveState] || "正在更新";
      progressPercent.textContent = indeterminate ? "" : `${Math.round(progress)}%`;
      progressMessage.textContent = updateInstallStarting ? "正在启动安装程序，请保持课藏运行…" : (update.install_message || "正在更新课藏…");
      progressBox.classList.toggle("is-indeterminate", indeterminate);
      progressTrack.classList.toggle("is-indeterminate", indeterminate);
      progressTrack.hidden = false;
      if (indeterminate) {
        progressTrack.removeAttribute("aria-valuenow");
        progressFill.style.width = "";
      } else {
        progressTrack.setAttribute("aria-valuenow", String(Math.round(progress)));
        progressFill.style.width = `${progress}%`;
      }
    } else {
      progressTrack.hidden = true;
      progressFill.style.width = "0";
    }

    const guidance = byId("update-guidance");
    guidance.textContent = "";
    if (available) {
      guidance.hidden = false;
      if (updateInstallStarting && canInstall) {
        const title = document.createElement("strong");
        title.textContent = "正在启动安装：";
        guidance.append(title, "课藏即将自动下载、校验并替换程序。请保持程序运行，不要同时打开多个课藏或手动解压。");
      } else if (activeInstall && canInstall) {
        const title = document.createElement("strong");
        if (installState === "restarting") {
          title.textContent = "正在重启：";
          guidance.append(title, "新版本已通过校验并写入磁盘，课藏正在启动新版本。登录态、目录缓存、设置和已下载的教材都会保留；若等待过久，请手动重新打开课藏。");
        } else {
          title.textContent = "更新进行中：";
          guidance.append(title, "请保持课藏运行，不要重复点击或手动解压。只有摘要与 SHA-256 均匹配且新程序自检通过后才会替换；任何一步失败都会保留旧版本。");
        }
      } else if (installFailed) {
        const title = document.createElement("strong");
        title.textContent = "旧版本未被破坏：";
        guidance.append(title, `${updateInstallErrorMessage()}可以点击“重试安装”，或使用“手动下载压缩包”从发布页下载。登录态、目录缓存、设置和教材都保留。`);
      } else if (canInstall) {
        const title = document.createElement("strong");
        title.textContent = "安装时会发生什么：";
        guidance.append(title, "课藏会核对 GitHub Release 资产摘要与 SHA-256，校验通过后解压当前平台程序，确认新版本能运行后替换并自动重启。登录态、目录缓存、设置和已下载的教材都保留；升级时请不要同时打开多个课藏。");
      } else if (update.download_url) {
        const title = document.createElement("strong");
        title.textContent = "需要手动更新：";
        guidance.append(title, "当前发布没有为这个平台提供可自动校验的安装包。请退出课藏，手动下载压缩包并核对 SHA-256；解压后保留旧程序同目录的隐藏凭据与目录缓存，用新程序替换旧程序。登录态与设置会保留。");
      } else {
        guidance.textContent = "这个 Release 没有提供当前平台（系统与架构）的下载资产。请打开项目发布页查看支持的平台与安装方式；不要从来源不明的地址下载同名文件。";
      }
    } else if (update.status === "development" && update.release_url) {
      guidance.hidden = false;
      guidance.textContent = "源码构建不会自动判断版本新旧。正式用户请从项目 GitHub 发布页下载对应平台的程序；不要用来源不明的文件替换当前程序。";
    } else {
      guidance.hidden = true;
    }
    retry.hidden = updateBusy || installing || installFailed || update.status === "disabled" || update.status === "unchecked";
    retry.disabled = updateBusy || installing;
  }

  function updateWait(milliseconds) {
    return new Promise((resolve) => window.setTimeout(resolve, milliseconds));
  }

  async function fetchUpdateStatus() {
    const response = await fetch("/api/update/status", { cache: "no-store", headers: { Accept: "application/json" } });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const data = await response.json();
    if (!data || typeof data !== "object") throw new Error("invalid update response");
    return data;
  }

  async function waitForUpdateRestart() {
    const previousVersion = update.current_version || "";
    const target = update.latest_version || "";
    const deadline = Date.now() + 90000;
    update = { ...update, install_state: "restarting", install_progress: 100, install_message: "更新已安装，正在重启课藏…" };
    renderUpdate();
    while (Date.now() < deadline) {
      await updateWait(700);
      try {
        const data = await fetchUpdateStatus();
        if (data.install_state === "error") {
          update = data;
          updateInstallStarting = false;
          renderUpdate();
          showToast("自动重启没有完成；新版本已写入磁盘，请手动重新打开课藏。");
          return;
        }
        if (!data.install_state && data.current_version && data.current_version !== previousVersion) {
          window.location.reload();
          return;
        }
        if (data.install_state && data.install_state !== "restarting") {
          update = data;
          renderUpdate();
        }
      } catch (_) {
        // The old process releases the port before the new one starts listening.
      }
    }
    update = {
      ...update,
      install_state: "error",
      install_message: `等待自动重启超时。${target ? `新版本 ${target}` : "更新"}已经通过校验并写入磁盘，请手动重新打开课藏。`,
    };
    updateInstallStarting = false;
    renderUpdate();
    showToast("等待自动重启超时；请手动重新打开课藏。");
  }

  async function pollUpdateInstall() {
    if (updateInstallPolling) return;
    updateInstallPolling = true;
    let disconnected = 0;
    try {
      while (updateInstallIsActive()) {
        if (update.install_state === "restarting") {
          await waitForUpdateRestart();
          return;
        }
        await updateWait(500);
        let data;
        try {
          data = await fetchUpdateStatus();
          disconnected = 0;
        } catch (_) {
          disconnected += 1;
          if (update.install_state === "restarting" || disconnected >= 2) {
            await waitForUpdateRestart();
            return;
          }
          continue;
        }
        update = data;
        if (update.install_state === "error") {
          updateInstallStarting = false;
          renderUpdate();
          showToast("自动更新没有完成；旧版本仍可正常使用。");
          return;
        }
        if (!update.install_state) {
          updateInstallStarting = false;
          renderUpdate();
          window.location.reload();
          return;
        }
        renderUpdate();
      }
    } finally {
      updateInstallPolling = false;
    }
  }

  async function installUpdate() {
    if (updateInstallStarting || updateInstallIsActive(update.install_state) || !updateCanInstall()) return;
    updateInstallStarting = true;
    renderUpdate();
    try {
      const response = await fetch("/api/update/install", {
        method: "POST",
        cache: "no-store",
        headers: { "Content-Type": "application/json", Accept: "application/json" },
      });
      let data = {};
      try { data = await response.json(); } catch (_) { /* handled below */ }
      if (!response.ok) {
        if (response.status === 409) {
          try {
            const latestStatus = await fetchUpdateStatus();
            updateInstallStarting = false;
            update = latestStatus;
            renderUpdate();
            if (update.install_state === "restarting") await waitForUpdateRestart();
            else if (updateInstallIsActive(update.install_state)) pollUpdateInstall();
            else showToast(data.error || "当前没有可以安装的更新，请先重新检查。");
            return;
          } catch (_) { /* fall through with the original error */ }
        }
        throw new Error(data.error || `无法启动自动更新（HTTP ${response.status}）`);
      }
      if (!data || typeof data !== "object") throw new Error("本地服务返回了无法识别的安装响应。");
      update = data;
      updateInstallStarting = false;
      renderUpdate();
      if (update.install_state === "error") {
        showToast(update.install_message || "自动更新没有完成；旧版本仍可正常使用。");
      } else if (update.install_state === "restarting") {
        await waitForUpdateRestart();
      } else if (updateInstallIsActive(update.install_state)) {
        pollUpdateInstall();
      } else {
        window.location.reload();
      }
    } catch (error) {
      updateInstallStarting = false;
      update = {
        ...update,
        install_state: "error",
        install_message: `无法启动自动更新：${error.message || "本地服务没有响应。"}旧版本仍可使用，可稍后重试或手动下载。`,
      };
      renderUpdate();
      showToast("自动更新没有启动；旧版本仍可正常使用。");
    }
  }

  function openUpdateDialog() {
    renderUpdate();
    const dialog = byId("update-dialog");
    if (typeof dialog.showModal === "function") {
      if (!dialog.open) dialog.showModal();
    }
  }

  async function refreshUpdate(force, options = {}) {
    if (options.openDialog) openUpdateDialog();
    if (updateBusy) return;
    if (force && update.status === "disabled") return;
    updateBusy = true;
    renderUpdate();
    try {
      const response = await fetch(force ? "/api/update/check" : "/api/update/status", {
        method: force ? "POST" : "GET",
        cache: "no-store",
        headers: force ? { "Content-Type": "application/json", Accept: "application/json" } : { Accept: "application/json" },
      });
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      const data = await response.json();
      if (!data || typeof data !== "object") throw new Error("invalid update response");
      update = data;
    } catch (_) {
      update = { ...update, status: "error", available: false, stale: false, message: "无法连接本地服务检查更新，请稍后重试。" };
      if (options.openDialog) showToast("暂时无法检查更新；教材目录、登录与下载不受影响。");
    } finally {
      updateBusy = false;
      renderUpdate();
    }
  }

  async function logout() {
    if (logoutBusy) return;
    logoutBusy = true;
    const warning = byId("account-warning");
    warning.hidden = true;
    warning.textContent = "";
    renderAuth();
    try {
      const response = await fetch("/api/logout", { method: "POST", headers: { "Content-Type": "application/json", Accept: "application/json" } });
      let data = {};
      try { data = await response.json(); } catch (_) { /* handled below */ }
      if (!response.ok) throw new Error(data.error || `退出失败（HTTP ${response.status}）`);
      authEpoch += 1;
      window.clearTimeout(pollTimer);
      pollTimer = 0;
      reauthPrompted = false;
      clearPendingDownload();
      auth = { logged_in: false, user: undefined, check_failed: false, reauth_required: false, login: { status: "idle", message: "已退出登录，请重新扫码。" } };
      showToast("已退出登录，本机凭据已删除。");
    } catch (error) {
      warning.textContent = error.message || "退出失败，请稍后重试。";
      warning.hidden = false;
    } finally {
      logoutBusy = false;
      renderAuth();
      updateBatchBar();
    }
  }

  function openAccountDialog() {
    renderAuth();
    const dialog = byId("account-dialog");
    if (typeof dialog.showModal === "function") {
      if (!dialog.open) dialog.showModal();
    } else {
      dialog.setAttribute("open", "");
    }
  }

  function clearPendingDownload() {
    pendingDownloadEntries = null;
    window.clearTimeout(pendingDownloadTimer);
    pendingDownloadTimer = 0;
  }

  function schedulePendingDownloadResume() {
    if (!pendingDownloadEntries || !auth.logged_in) return;
    window.clearTimeout(pendingDownloadTimer);
    pendingDownloadTimer = window.setTimeout(() => {
      pendingDownloadTimer = 0;
      resumePendingDownload();
    }, 0);
  }

  async function resumePendingDownload() {
    const entries = pendingDownloadEntries;
    if (!entries || !auth.logged_in) return;
    pendingDownloadEntries = null;
    const dialog = byId("account-dialog");
    if (dialog && dialog.open) dialog.close();
    batchFeedback = "登录成功，正在继续取回刚才选择的版本…";
    updateBatchBar();
    await downloadEntries(entries);
  }

  function beginLoginForDownload(entries, message) {
    if (!entries.length) return;
    pendingDownloadEntries = entries.map((entry) => ({ ...entry }));
    batchFeedback = message;
    updateBatchBar();
    if (auth.logged_in) {
      schedulePendingDownloadResume();
      return;
    }
    openAccountDialog();
    const status = auth.login && auth.login.status;
    if (!["starting", "waiting", "scanned"].includes(status)) startLogin();
  }

  /* ---------- download flow ---------- */

  function openResult(data, requestItems) {
    const results = Array.isArray(data.results) ? data.results : [];
    const succeeded = results.filter((result) => result.ok).length;
    const failed = results.length - succeeded;
    byId("result-dialog-summary").textContent = `成功 ${succeeded} 项，失败 ${failed} 项。下载目录：${data.out_dir || "—"}`;
    byId("result-list").innerHTML = results.length
      ? results.map((result, index) => {
        const item = requestItems[index] || {};
        const status = result.ok ? "已保存到本机" : "取回失败";
        const extra = result.ok
          ? `<p class="result-item-line">保存位置：<strong>${esc(result.path || "")}</strong></p>
             <p class="result-item-line">大小：${esc(formatSize(result.bytes))} · 来源：${result.authenticated ? "官方登录接口" : "官方公开地址"}</p>
             <p class="result-item-line">SHA-256：${esc(result.sha256 || "")}</p>`
          : `<p class="result-item-line">${esc(result.error || "官方暂未返回文件，请稍后重试。")}</p>`;
        return `<section class="result-item${result.ok ? "" : " failed"}">
          <div class="result-item-head"><h3 class="result-item-title">${esc(result.title || "未知教材")} · ${esc(result.label || item.version || "")}</h3><span class="result-item-status">${status}</span></div>
          ${extra}
        </section>`;
      }).join("")
      : `<p class="version-note">本次请求没有返回结果。</p>`;
    const dialog = byId("result-dialog");
    const openFolder = byId("result-open-folder");
    openFolder.hidden = succeeded === 0;
    openFolder.disabled = false;
    if (typeof dialog.showModal === "function") {
      if (!dialog.open) dialog.showModal();
    } else {
      dialog.setAttribute("open", "");
    }
  }

  async function downloadEntries(entries) {
    if (downloadBusy || !entries.length) return;
    const items = entries.map((entry) => ({ book_id: entry.bookId, version: entry.version }));
    const needAuth = entries.some((entry) => !entry.public);
    downloadBusy = true;
    batchFeedback = needAuth ? "正在校验官方登录状态…" : "正在从官方地址取回文件…";
    updateBatchBar();
    try {
      if (needAuth) {
        const current = await refreshAuth();
        if (!current) {
          batchFeedback = "无法校验官方登录状态，本次没有下载任何文件，请稍后重试。";
          updateBatchBar();
          return;
        }
        if (!current.logged_in) {
          const message = current.reauth_required
            ? "官方登录已过期或已失效，请重新扫码登录后再取回。"
            : current.check_failed
              ? "暂时无法验证官方登录状态，本次没有下载任何文件，请稍后重试。"
              : "所选版本需要登录官方账号，请先用官方 App 扫码登录后再取回。";
          if (current.check_failed) {
            batchFeedback = message;
            updateBatchBar();
          } else {
            beginLoginForDownload(entries, message);
          }
          return;
        }
      }
      batchFeedback = "正在从官方地址取回文件，请保持本页打开…";
      updateBatchBar();
      let response;
      try {
        response = await fetch("/api/download", {
          method: "POST",
          headers: { "Content-Type": "application/json", Accept: "application/json" },
          body: JSON.stringify({ items }),
        });
      } catch (_) {
        batchFeedback = "无法连接本地取回服务，请确认应用仍在运行。";
        updateBatchBar();
        return;
      }
      let data = {};
      try { data = await response.json(); } catch (_) { /* handled below */ }
      if (!response.ok) {
        if (response.status === 401) {
          const current = await refreshAuth();
          const message = data.error || "官方登录已失效，请重新扫码登录后再取回。";
          if (current && current.check_failed) {
            batchFeedback = "暂时无法验证官方登录状态，本次没有下载任何文件，请稍后重试。";
            updateBatchBar();
          } else if (current) {
            beginLoginForDownload(entries, message);
          } else {
            batchFeedback = message;
            updateBatchBar();
          }
        } else if (response.status === 503) {
          await refreshAuth();
          batchFeedback = data.error || "暂时无法验证官方登录状态，本次没有下载任何文件，请稍后重试。";
          updateBatchBar();
        } else {
          batchFeedback = data.error || `取回失败（HTTP ${response.status}），请稍后重试。`;
          updateBatchBar();
        }
        return;
      }
      const results = Array.isArray(data.results) ? data.results : [];
      results.forEach((result, index) => {
        if (result && result.ok && items[index]) {
          selected.delete(optionKey(items[index].book_id, items[index].version));
        }
      });
      const remaining = entries.filter((entry, index) => !(results[index] && results[index].ok));
      batchFeedback = "";
      renderBooks();
      renderSelectionPanel();
      updateBatchBar();
      if (data.reauth_required && remaining.length) {
        const current = await refreshAuth();
        const message = data.auth_error || "官方登录已过期或已失效，请重新扫码登录后再取回剩余版本。";
        if (current && !current.check_failed) {
          beginLoginForDownload(remaining, message);
        } else {
          batchFeedback = message;
          updateBatchBar();
        }
        if (results.some((result) => result && result.ok)) {
          showToast("已取回部分文件；官方登录已失效，请重新扫码后再取回剩余版本。");
        }
        return;
      }
      openResult(data, items);
    } finally {
      downloadBusy = false;
      updateBatchBar();
    }
  }

  async function downloadSelected() {
    if (downloadBusy || selected.size === 0) return;
    await downloadEntries([...selected.values()]);
  }

  async function openResultFolder() {
    const button = byId("result-open-folder");
    if (button.disabled) return;
    button.disabled = true;
    try {
      const response = await fetch("/api/open-folder", {
        method: "POST",
        cache: "no-store",
        headers: { "Content-Type": "application/json", Accept: "application/json" },
        body: "{}",
      });
      let data = {};
      try { data = await response.json(); } catch (_) { /* handled below */ }
      if (!response.ok) {
        showToast(data.error || "无法打开下载文件夹，请手动打开结果中的保存位置。");
      }
    } catch (_) {
      showToast("无法连接本地服务打开文件夹，请手动打开结果中的下载目录。");
    } finally {
      button.disabled = false;
    }
  }

  /* ---------- event wiring ---------- */

  function bindEvents() {
    byId("stage-list").addEventListener("click", (event) => {
      const button = event.target.closest("[data-stage]");
      if (!button) return;
      state.stage = button.dataset.stage;
      state.subject = "all";
      state.edition = "all";
      clearSearch();
      renderStages();
      renderFacets();
      renderBooks();
    });

    byId("subject-chips").addEventListener("click", (event) => {
      const button = event.target.closest("[data-subject]");
      if (!button) return;
      state.subject = button.dataset.subject;
      state.edition = "all";
      clearSearch();
      if (state.subject !== "all") {
        const firstEdition = orderedValues(state.stage, "edition").find((edition) => edition !== "未标注" && books.some((book) => book.stage === state.stage && book.subject === state.subject && book.edition === edition && (!state.activeOnly || book.active)));
        if (firstEdition) state.edition = firstEdition;
      }
      renderFacets();
      renderBooks();
    });

    byId("edition-chips").addEventListener("click", (event) => {
      const button = event.target.closest("[data-edition]");
      if (!button) return;
      state.edition = button.dataset.edition;
      clearSearch();
      renderFacets();
      renderBooks();
    });

    let searchTimer = 0;
    byId("search-input").addEventListener("input", (event) => {
      window.clearTimeout(searchTimer);
      const value = event.target.value;
      searchTimer = window.setTimeout(() => {
        state.query = value;
        renderBooks();
      }, 110);
    });

    byId("active-only").addEventListener("change", (event) => {
      state.activeOnly = event.target.checked;
      validateSelection();
      renderStages();
      renderFacets();
      renderBooks();
    });

    byId("sort-select").addEventListener("change", (event) => {
      state.sort = event.target.value;
      renderBooks();
    });

    byId("book-list").addEventListener("change", (event) => {
      const checkbox = event.target.closest("[data-option]");
      if (!checkbox) return;
      const bookId = checkbox.dataset.bookId;
      const version = checkbox.dataset.version;
      const book = findBook(bookId);
      const option = book && findOption(book, version);
      if (!book || !option) return;
      const key = optionKey(bookId, version);
      if (checkbox.checked) {
        selected.set(key, { bookId, version, title: book.title, label: option.label, public: Boolean(option.public) });
      } else {
        selected.delete(key);
      }
      batchFeedback = "";
      const label = checkbox.closest(".option-item");
      if (label) label.classList.toggle("is-selected", checkbox.checked);
      const row = checkbox.closest(".book-row");
      if (row) row.classList.toggle("selected", bookSelected(bookId));
      renderSelectionPanel();
      updateBatchBar();
    });

    byId("book-list").addEventListener("click", (event) => {
      const target = event.target.closest("[data-open-book]");
      if (target) openBook(target.dataset.openBook);
    });

    byId("book-list").addEventListener("error", (event) => {
      if (!event.target || event.target.tagName !== "IMG") return;
      const cover = event.target.closest(".book-cover");
      if (cover) cover.classList.add("no-cover");
      event.target.remove();
    }, true);

    byId("detail-content").addEventListener("click", async (event) => {
      if (event.target.closest("#detail-close")) {
        byId("detail-dialog").close();
        return;
      }
      const takeVersion = event.target.closest("[data-take-version]");
      if (takeVersion) {
        const book = findBook(takeVersion.dataset.takeBook);
        const option = book && findOption(book, takeVersion.dataset.takeVersion);
        if (!book || !option) return;
        byId("detail-dialog").close();
        await downloadEntries([{
          bookId: book.id,
          version: option.key,
          title: book.title,
          label: option.label,
          public: Boolean(option.public),
        }]);
        return;
      }
      const target = event.target.closest("[data-copy-id]");
      if (!target) return;
      const id = target.dataset.copyId;
      try {
        await navigator.clipboard.writeText(id);
        const old = target.textContent;
        target.textContent = "已复制 ✓";
        window.setTimeout(() => { target.textContent = old; }, 1500);
      } catch (_) {
        window.prompt("复制资源 ID", id);
      }
    });

    byId("detail-content").addEventListener("error", (event) => {
      if (!event.target || event.target.tagName !== "IMG") return;
      const cover = event.target.closest(".detail-cover");
      if (cover) cover.classList.add("no-cover");
      event.target.remove();
    }, true);

    byId("detail-dialog").addEventListener("click", (event) => {
      if (event.target === byId("detail-dialog")) byId("detail-dialog").close();
    });

    byId("clear-selection").addEventListener("click", clearSelection);
    byId("batch-clear").addEventListener("click", clearSelection);
    byId("batch-download").addEventListener("click", downloadSelected);
    byId("batch-review").addEventListener("click", () => setSelectionPanelOpen(!sessionPanelOpen));
    byId("selection-list").addEventListener("click", (event) => {
      const button = event.target.closest("[data-remove-selection]");
      if (!button) return;
      const list = byId("selection-list");
      const item = button.closest(".selection-item");
      const items = list ? [...list.querySelectorAll(".selection-item")] : [];
      const index = item ? items.indexOf(item) : 0;
      removeSelection(button.dataset.bookId, button.dataset.version, index);
    });

    const themeSwitch = byId("theme-switch");
    if (themeSwitch) {
      themeSwitch.addEventListener("click", (event) => {
        const button = event.target.closest("[data-theme-choice]");
        if (!button) return;
        setThemePreference(button.dataset.themeChoice);
      });
    }

    byId("account-button").addEventListener("click", openAccountDialog);
    byId("account-close").addEventListener("click", () => byId("account-dialog").close());
    byId("account-dialog").addEventListener("click", (event) => {
      if (event.target === byId("account-dialog")) byId("account-dialog").close();
    });
    byId("account-dialog").addEventListener("close", () => {
      if (!pendingDownloadEntries) return;
      clearPendingDownload();
      batchFeedback = "已取消扫码登录，本次没有下载任何文件。";
      updateBatchBar();
    });
    byId("login-button").addEventListener("click", startLogin);
    byId("logout-button").addEventListener("click", logout);
    byId("retry-auth").addEventListener("click", async () => {
      const result = await refreshAuth({ showToast: true });
      if (result && !result.logged_in && !["starting", "waiting", "scanned"].includes(result.login?.status)) {
        showToast("当前没有有效的官方登录，请重新扫码。");
      }
    });

    byId("update-banner-button").addEventListener("click", openUpdateDialog);
    byId("update-check-button").addEventListener("click", () => refreshUpdate(true, { openDialog: true }));
    byId("update-install").addEventListener("click", installUpdate);
    byId("update-retry").addEventListener("click", () => refreshUpdate(true, { openDialog: false }));
    byId("update-close").addEventListener("click", () => byId("update-dialog").close());
    byId("update-close-button").addEventListener("click", () => byId("update-dialog").close());
    byId("update-dialog").addEventListener("click", (event) => {
      if (event.target === byId("update-dialog")) byId("update-dialog").close();
    });

    byId("result-close").addEventListener("click", () => byId("result-dialog").close());
    byId("result-ok").addEventListener("click", () => byId("result-dialog").close());
    byId("result-open-folder").addEventListener("click", openResultFolder);
    byId("result-dialog").addEventListener("click", (event) => {
      if (event.target === byId("result-dialog")) byId("result-dialog").close();
    });

    document.addEventListener("keydown", (event) => {
      const active = document.activeElement;
      const typing = active && (active.tagName === "INPUT" || active.tagName === "TEXTAREA" || active.tagName === "SELECT" || active.isContentEditable);
      const anyDialogOpen = Boolean(document.querySelector("dialog[open]"));
      if (event.key === "/" && !typing && !anyDialogOpen) {
        event.preventDefault();
        byId("search-input").focus();
      }
      if (event.key === "Escape" && sessionPanelOpen && !anyDialogOpen) {
        event.preventDefault();
        setSelectionPanelOpen(false);
        byId("batch-review").focus();
      }
    });
  }

  async function loadCatalog() {
    try {
      const response = await fetch("/api/catalog", { cache: "no-store", headers: { Accept: "application/json" } });
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      const data = await response.json();
      catalog = data && typeof data === "object" ? data : { books: [], taxonomy: {} };
      books = Array.isArray(catalog.books) ? catalog.books : [];
      taxonomy = catalog.taxonomy || {};
      buildSearchBlobs();
      initFilters();
      renderStats();
      renderStages();
      renderFacets();
      renderBooks();
    } catch (_) {
      byId("result-heading").textContent = "无法读取本地目录";
      byId("result-summary").textContent = "请确认本地取回应用仍在运行，然后刷新页面。";
      byId("book-list").innerHTML = "";
      byId("empty-state").hidden = false;
      byId("empty-title").textContent = "目录暂时不可用";
      byId("empty-text").textContent = "本地服务没有返回教材目录。";
      byId("footer-sync").textContent = "目录读取失败";
    }
  }

  function initApp() {
    applyTheme();
    bindThemeMedia();
    bindEvents();
    updateBatchBar();
    loadCatalog();
    refreshAuth();
    refreshUpdate(false);
    const checkUpdatesInBackground = () => {
      if (document.hidden || updateBusy || updateInstallStarting || updateInstallIsActive(update.install_state)) return;
      refreshUpdate(false);
    };
    window.setInterval(checkUpdatesInBackground, 30 * 60 * 1000);
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden) checkUpdatesInBackground();
    });
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", initApp, { once: true });
  } else {
    initApp();
  }
})();
