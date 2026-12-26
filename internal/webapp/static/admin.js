"use strict";

// The admin panel. app.js loads this file the first time an admin opens it.

const adminSections = [
  { id: "drives", label: "Ổ đĩa", hint: "Thêm, rút ổ và chia đều ảnh", icon: "drive" },
  { id: "backups", label: "Sao lưu", hint: "Google Drive và ổ sao lưu", icon: "cloud" },
  { id: "people", label: "Người dùng", hint: "Tài khoản, mật khẩu, hạn mức", icon: "people" },
  { id: "settings", label: "Cài đặt máy chủ", hint: "Giới hạn tải lên, thời gian giữ ảnh đã xoá", icon: "gear" },
  { id: "debug", label: "Gỡ lỗi", hint: "Ảnh lỗi, nhật ký, khởi động lại", icon: "wrench" },
];

const adminProblems = {
  not_found: "Không còn mục này. Tải lại trang rồi xem lại.",
  admin_failed: "Máy chủ không làm được việc này. Xem Gỡ lỗi → Nhật ký.",
  database_unavailable: "Cơ sở dữ liệu không trả lời. Đợi một phút rồi thử lại.",
  invalid_credentials: "Mật khẩu không đúng.",
  drive_last: "Đây là ổ duy nhất đang nhận ảnh. Thêm hoặc bật một ổ khác trước.",
  drive_in_use: "Ổ này vẫn còn ảnh hoặc đang cắm.",
  drive_offline: "Ổ này đang không cắm.",
  drive_unknown: "Không có ổ này.",
  drive_damaged: "Ổ trả về dữ liệu khác với lúc ghi. Đừng dùng ổ này nữa.",
  drive_test_failed: "Không ghi hoặc đọc được ổ này. Xem Gỡ lỗi → Nhật ký.",
  backup_busy: "Việc này đang chờ hoặc đang chạy.",
  backup_finished: "Việc này đã kết thúc.",
  email_invalid: "Email không hợp lệ.",
  email_taken: "Email này đã có tài khoản.",
  last_admin: "Đây là quản trị viên duy nhất. Hãy cho một người khác làm quản trị trước.",
  setting_invalid: "Giá trị này nằm ngoài mức cho phép.",
  check_running: "Đang kiểm tra rồi.",
  upload_incomplete: "Máy chủ chưa nhận đủ ảnh này. Hãy gửi lại ảnh từ điện thoại.",
  upload_moved_on: "Ảnh này vừa đổi trạng thái. Xem lại danh sách.",
};

const driveProblems = {
  not_connected: "Chưa cắm ổ",
  other_drive: "Có một ổ khác đang nằm ở chỗ của ổ này",
  not_writable: "Ổ chỉ đọc được, không ghi được",
  not_a_drive: "Đây chỉ là thư mục trên ổ chính, chưa có ổ nào được gắn vào",
  invalid_name: "Tên thư mục chỉ được dùng chữ thường, số và dấu gạch ngang",
  known_as: "Ổ này đã được thêm dưới tên khác",
  same_as_other: "Cùng một ổ với ổ đang dùng",
};

const driveStates = { active: "Đang nhận ảnh mới", read_only: "Chỉ giữ ảnh cũ", draining: "Đang chuyển hết ảnh đi" };

const backupProblems = {
  destination_disabled: "Chỗ sao lưu này đang tắt.",
  folder_missing: "Không thấy ổ sao lưu. Hãy cắm lại ổ.",
  google_config_missing: "Chưa kết nối Google Drive.",
  key_missing: "Thiếu file mật khẩu sao lưu trên máy chủ.",
  recovery_kit_missing: "Thiếu bộ khôi phục đã mã hóa. Hãy chạy make recovery-kit trên máy chủ.",
  same_disk: "Ổ sao lưu trùng với ổ chứa ảnh. Hỏng ổ thì mất cả hai, hãy chọn ổ khác.",
  drive_offline: "Có ổ ảnh đang không cắm nên chưa sao lưu đủ.",
  asset_missing: "Có ảnh bị thiếu file. Vào Gỡ lỗi → Kiểm tra file ảnh.",
  asset_verification_failed: "Có ảnh trong bản sao lưu không khớp với bản gốc.",
  database_dump_failed: "Không xuất được cơ sở dữ liệu.",
  database_unavailable: "Cơ sở dữ liệu không trả lời.",
  repository_unavailable: "Không mở được kho sao lưu. Kiểm tra mạng hoặc ổ sao lưu.",
  repository_changed: "Kho sao lưu ở đây khác với kho đã dùng trước đó.",
  repository_missing: "Không thấy kho sao lưu đã dùng trước đó.",
  repository_init_failed: "Không tạo được kho sao lưu. Kiểm tra chỗ trống và mạng.",
  repository_locked: "Kho sao lưu đang bị khoá bởi một lần chạy khác.",
  repository_check_failed: "Kho sao lưu có lỗi. Bản sao lưu này có thể không dùng được.",
  sample_restore_failed: "Khôi phục thử không thành công.",
  snapshot_failed: "Sao lưu dở dang. Kiểm tra chỗ trống và mạng.",
  retention_failed: "Đã sao lưu xong nhưng chưa dọn được bản cũ.",
};

const backupSteps = {
  database_dump: "Đang xuất cơ sở dữ liệu",
  snapshot: "Đang sao lưu ảnh",
  retention: "Đang dọn bản cũ",
  repository_check: "Đang kiểm tra kho sao lưu",
  sample_restore: "Đang khôi phục thử vài ảnh",
};

const destinationNames = { folder: "Ổ sao lưu", gdrive: "Google Drive" };

const adminSettings = {
  strategy: { title: "Cách chia ảnh", text: "Theo phần trăm: ổ to nhận nhiều hơn, các ổ đầy ngang nhau. Theo dung lượng: mỗi ổ nhận số GB bằng nhau.", options: { percent: "Theo phần trăm", bytes: "Theo dung lượng" } },
  balance: { title: "Tự chia đều", text: "Khi các ổ lệch nhau, máy chủ tự chuyển bớt ảnh từ ổ đầy sang ổ trống.", toggle: true },
  balance_threshold_percent: { title: "Lệch bao nhiêu thì chuyển", text: "Số nhỏ thì chia đều hơn nhưng phải chuyển ảnh thường xuyên hơn.", unit: "%" },
  balance_mb_per_second: { title: "Tốc độ chuyển", text: "Giữ thấp để xem và tải ảnh không bị chậm. 0 là nhanh hết mức.", unit: "MB/giây" },
  balance_night_only: { title: "Chỉ chuyển ban đêm", text: "Chỉ chuyển ảnh từ 1 giờ đến 6 giờ sáng.", toggle: true },
  uploads_paused: { title: "Tạm dừng nhận ảnh", text: "Không ai gửi được ảnh mới. Xem ảnh vẫn bình thường.", toggle: true },
  minimum_free_gb: { title: "Chừa trống trên mỗi ổ", text: "Ổ còn ít hơn mức này thì không nhận thêm ảnh.", unit: "GB" },
  concurrent_uploads: { title: "Số ảnh nhận cùng lúc", text: "Cho cả nhà. Tăng lên nếu mạng và ổ nhanh.", unit: "ảnh" },
  concurrent_uploads_per_user: { title: "Số ảnh nhận cùng lúc của một người", text: "Để một người gửi nhiều không làm chậm người khác.", unit: "ảnh" },
  trash_retention_days: { title: "Giữ ảnh đã xoá", text: "Hết thời gian này, ảnh trong Đã xoá gần đây bị xoá hẳn.", unit: "ngày" },
  debug_log: { title: "Ghi nhật ký chi tiết", text: "Bật khi đang tìm lỗi, xong thì tắt.", toggle: true },
};

const eventNames = {
  "drive.add": "Thêm ổ", "drive.state": "Đổi cách dùng ổ", "drive.remove": "Gỡ ổ", "drive.forget": "Bỏ ổ đã mất",
  "balancer.run": "Chia đều ngay", "balancer.stop": "Dừng chia đều",
  "backup.schedule": "Đổi lịch sao lưu", "backup.destination": "Đổi chỗ sao lưu", "backup.start": "Chạy sao lưu", "backup.cancel": "Dừng sao lưu",
  "person.create": "Tạo tài khoản", "person.role": "Đổi quyền", "person.quota": "Đổi hạn mức", "person.disable": "Khoá tài khoản",
  "person.enable": "Mở khoá tài khoản", "person.sign-out": "Đăng xuất mọi thiết bị", "person.remove-keys": "Thu hồi khoá gửi ảnh",
  "person.reset-mfa": "Tắt xác thực 2 bước", "person.reset-password": "Đặt lại mật khẩu",
  "settings.change": "Đổi cài đặt", "upload.retry": "Thử lại ảnh lỗi", "upload.remove": "Xoá ảnh lỗi",
  "check.start": "Kiểm tra file ảnh", "previews.rebuild": "Tạo lại ảnh xem trước", "server.restart": "Khởi động lại",
};

const admin = { page: null, section: "", shown: "", timer: null, turn: 0, logLevel: "INFO", logSearch: "" };

// ---------------------------------------------------------------- helpers

// Drives are sold in units of 1000, so the panel counts the same way.
function driveSize(bytes) {
  const units = [["TB", 1e12, 2], ["GB", 1e9, 1], ["MB", 1e6, 0]];
  const [unit, size, digits] = units.find((entry) => bytes >= entry[1]) || ["KB", 1e3, 0];
  return (bytes / size).toLocaleString("vi-VN", { maximumFractionDigits: digits }) + " " + unit;
}

function timeAgo(value) {
  const minutes = Math.round((Date.now() - new Date(value).getTime()) / 60000);
  if (minutes < 1) return "vừa xong";
  if (minutes < 60) return minutes + " phút trước";
  if (minutes < 60 * 24) return Math.round(minutes / 60) + " giờ trước";
  if (minutes < 60 * 24 * 14) return Math.round(minutes / 60 / 24) + " ngày trước";
  return fullFormat.format(new Date(value));
}

function timeLong(seconds) {
  if (seconds < 3600) return Math.max(1, Math.round(seconds / 60)) + " phút";
  if (seconds < 86400) return Math.round(seconds / 3600) + " giờ";
  return Math.round(seconds / 86400) + " ngày";
}

const driveName = (name) => (name === "main" ? "Ổ chính" : name);

class AdminProblem extends Error {
  constructor(code, message) {
    super(message);
    this.code = code;
  }
}

async function adminFetch(path, method, body) {
  const options = { method };
  if (body !== undefined) {
    options.headers = { "Content-Type": "application/json" };
    options.body = JSON.stringify(body);
  }
  const response = await api("/v1/admin/" + path, options);
  if (response.ok) return response;
  let problem = {};
  try {
    problem = await response.json();
  } catch { /* not from the panel's API */ }
  throw new AdminProblem(problem.code, adminProblems[problem.code] || problemMessages[problem.code] || problem.detail || "Lỗi " + response.status);
}

const adminGet = async (path) => (await adminFetch(path, "GET")).json();

// adminChange makes a change, asking for the password when the last check is
// too old. It returns undefined when the person gives up.
async function adminChange(path, method, body = {}) {
  let response;
  try {
    response = await adminFetch(path, method, body);
  } catch (error) {
    if (error.code !== "admin_locked") throw error;
    if (!(await askAdminPassword())) return undefined;
    response = await adminFetch(path, method, body);
  }
  return response.status === 204 ? null : response.json();
}

function askAdminPassword() {
  return new Promise((resolve) => {
    let unlocked = false;
    const input = el("input", { type: "password", autocomplete: "current-password", required: true });
    const problem = el("p", { class: "error", role: "alert" });
    const button = el("button", { type: "submit", class: "primary" }, "Tiếp tục");
    openSheet("Nhập mật khẩu của bạn",
      el("form", { onsubmit: async (event) => {
        event.preventDefault();
        button.disabled = true;
        problem.textContent = "";
        try {
          await adminFetch("unlock", "POST", { password: input.value });
          unlocked = true;
          closeSheet();
        } catch (error) {
          input.value = "";
          handleError(error, problem);
        }
        button.disabled = false;
      } },
      el("p", { class: "muted", text: "Cần mật khẩu để thay đổi máy chủ. Sau đó không hỏi lại trong 10 phút." }),
      el("label", { text: "Mật khẩu" }, input), problem, button));
    sheetOnClose = () => resolve(unlocked);
    focusInSheet(input);
  });
}

// adminDo runs a change from a button and then shows the new state.
async function adminDo(button, work, done) {
  if (button) button.disabled = true;
  try {
    const answer = await work();
    if (answer !== undefined && done) toast(done);
    return answer;
  } catch (error) {
    handleError(error);
    return undefined;
  } finally {
    if (button) button.disabled = false;
    refreshAdmin(true);
  }
}

function askAdminNumber({ title, text, value, unit, min, max, reset }) {
  return new Promise((resolve) => {
    let answer;
    const input = el("input", { type: "number", inputmode: "decimal", step: "any", min, max, required: true });
    input.value = value === null || value === undefined ? "" : value;
    openSheet(title,
      el("form", { onsubmit: (event) => {
        event.preventDefault();
        answer = Number(input.value);
        closeSheet();
      } },
      el("p", { class: "muted", text }),
      el("label", { text: "Từ " + min.toLocaleString("vi-VN") + " đến " + max.toLocaleString("vi-VN") + " " + unit }, input),
      el("button", { type: "submit", class: "primary" }, "Lưu")),
      reset ? el("button", { class: "secondary", onclick: () => {
        answer = null;
        closeSheet();
      } }, reset) : null);
    sheetOnClose = () => resolve(answer);
    focusInSheet(input);
  });
}

function askAdminChoice(title, entries) {
  return new Promise((resolve) => {
    let answer;
    const list = menu(entries.map((entry) => ({ ...entry, action: () => {} })));
    list.querySelectorAll("button").forEach((button, index) => {
      button.addEventListener("click", () => {
        answer = entries[index].value;
      }, { capture: true });
    });
    openSheet(title, list);
    sheetOnClose = () => setTimeout(() => resolve(answer));
  });
}

const adminCard = (title, ...content) => el("section", { class: "card admin-card" }, title ? el("h2", { text: title }) : null, ...content);
const adminNote = (text) => el("p", { class: "muted small", text });
const adminFact = (label, value, tone) => el("li", {}, el("span", { text: label }), el("span", { class: tone ? "admin-" + tone : "muted", text: value }));
const adminFacts = (...facts) => el("ul", { class: "admin-facts" }, facts.filter(Boolean));
const adminButtons = (...buttons) => el("div", { class: "admin-buttons" }, buttons.filter(Boolean));

function adminButton(label, action, kind = "secondary") {
  return el("button", { class: kind, onclick: (event) => action(event.currentTarget) }, label);
}

function adminBar(part, tone, label) {
  const fill = el("span", { class: "admin-fill" + (tone ? " admin-fill-" + tone : "") });
  fill.style.setProperty("width", Math.max(0, Math.min(100, part * 100)) + "%");
  return el("div", { class: "admin-bar", role: "progressbar", "aria-label": label, "aria-valuemin": "0", "aria-valuemax": "100", "aria-valuenow": String(Math.round(part * 100)) }, fill);
}

function adminStatus(tone, title, text, action) {
  return el("li", { class: "admin-status" },
    el("span", { class: "admin-dot admin-dot-" + tone, "aria-hidden": "true" }),
    el("div", {}, el("strong", { text: title }), text ? el("p", { class: "muted small", text }) : null),
    action ? el("button", { class: "text-button", onclick: () => go(action.go) }, action.label) : null);
}

function settingRow(name, data) {
  const setting = adminSettings[name];
  const value = data.values[name];
  const save = (next) => adminDo(null, () => adminChange("settings", "PATCH", { [name]: next }), "Đã lưu");
  const title = el("span", { class: "admin-setting" }, el("span", { text: setting.title }), el("span", { class: "muted small", text: setting.text }));
  if (setting.toggle) {
    const box = el("input", { type: "checkbox", role: "switch", checked: value, onchange: () => save(box.checked) });
    return el("li", {}, el("label", { class: "switch-row" }, title, box));
  }
  const shown = setting.options ? setting.options[value] : value.toLocaleString("vi-VN", { maximumFractionDigits: 1 }) + " " + setting.unit;
  return el("li", {}, el("button", { class: "admin-row", onclick: async () => {
    const standard = data.defaults[name];
    const next = setting.options
      ? await askAdminChoice(setting.title, Object.entries(setting.options).map(([key, label]) => ({ label, value: key, checked: key === value })))
      : await askAdminNumber({ title: setting.title, text: setting.text, value, unit: setting.unit, min: data.ranges[name].min, max: data.ranges[name].max,
        reset: data.changed.includes(name) ? "Về mặc định (" + standard.toLocaleString("vi-VN", { maximumFractionDigits: 1 }) + " " + setting.unit + ")" : "" });
    if (next !== undefined && next !== value) save(next);
  } }, title, el("span", { class: "admin-value", text: shown }), iconNode("forward")));
}

const settingRows = (names, data) => el("ul", { class: "admin-rows" }, names.map((name) => settingRow(name, data)));

// ---------------------------------------------------------------- overview

function overviewPage(data) {
  const statuses = [];
  const offline = data.drives.filter((drive) => !drive.online);
  for (const drive of offline) {
    statuses.push(adminStatus("bad", driveName(drive.name) + " không dùng được", (driveProblems[drive.problem] || drive.problem) + ". " + drive.files.toLocaleString("vi-VN") + " ảnh trên ổ này tạm thời không xem được.", { label: "Xem ổ", go: "admin/drives" }));
  }
  const taking = data.drives.filter((drive) => drive.online && drive.state === "active" && drive.free_bytes > drive.floor_bytes);
  if (data.uploads_paused) statuses.push(adminStatus("warn", "Đang tạm dừng nhận ảnh", "Không ai gửi được ảnh mới.", { label: "Bật lại", go: "admin/settings" }));
  else if (!taking.length) statuses.push(adminStatus("bad", "Hết chỗ nhận ảnh mới", "Mọi ổ đã đầy tới mức chừa trống. Hãy thêm một ổ.", { label: "Xem ổ", go: "admin/drives" }));
  for (const drive of data.detected.filter((item) => !item.problem)) {
    statuses.push(adminStatus("warn", "Có ổ mới: " + drive.name, driveSize(drive.total_bytes) + ", chưa được dùng.", { label: "Thêm", go: "admin/drives" }));
  }
  if (data.balancer.last_error) statuses.push(adminStatus("warn", "Lần chia đều gần nhất bị lỗi", "Ảnh gốc vẫn nằm nguyên chỗ cũ.", { label: "Xem", go: "admin/drives" }));
  const damaged = (data.balancer.damaged || []).length;
  if (damaged) statuses.push(adminStatus("bad", damaged + " ảnh có file bị hỏng", "Hãy khôi phục các ảnh này từ bản sao lưu.", { label: "Xem", go: "admin/debug" }));
  statuses.push(backupStatus(data.backups));
  if (data.counts.uploads_failed) statuses.push(adminStatus("warn", data.counts.uploads_failed + " ảnh gửi lên bị lỗi", "Có thể thử lại hoặc xoá.", { label: "Xem", go: "admin/debug" }));
  const healthy = !statuses.some((node) => node.querySelector(".admin-dot-bad, .admin-dot-warn"));
  if (healthy) statuses.unshift(adminStatus("ok", "Mọi thứ đang chạy tốt", "Các ổ đều cắm và còn chỗ."));

  const total = data.drives.reduce((sum, drive) => sum + drive.total_bytes, 0);
  const free = data.drives.reduce((sum, drive) => sum + drive.free_bytes, 0);
  const tile = (value, label) => el("div", { class: "admin-tile" }, el("strong", { text: value }), el("span", { class: "muted small", text: label }));
  return [
    adminCard("", el("ul", { class: "admin-statuses" }, statuses)),
    el("div", { class: "admin-tiles" },
      tile(data.counts.photos.toLocaleString("vi-VN"), "ảnh và video"),
      tile(driveSize(data.counts.photo_bytes), "dung lượng ảnh"),
      tile(driveSize(free), "còn trống / " + driveSize(total)),
      tile(String(data.counts.people), "người dùng")),
    adminCard("Máy chủ", adminFacts(
      adminFact("Chạy liên tục", timeLong(data.uptime_seconds)),
      adminFact("Phiên bản", data.version),
      adminFact("Bộ nhớ đang dùng", driveSize(data.memory_bytes)),
      adminFact("Cơ sở dữ liệu", driveSize(data.counts.database_bytes) + ", trả lời trong " + data.database_ms.toLocaleString("vi-VN", { maximumFractionDigits: 1 }) + " ms", data.database_ms > 500 ? "warn" : ""),
      adminFact("Phiên bản dữ liệu", String(data.counts.schema_version)),
      adminFact("Ảnh đang chờ kiểm tra", data.counts.uploads_waiting.toLocaleString("vi-VN")),
      adminFact("Ảnh đang chờ tạo bản xem trước", data.counts.photos_waiting.toLocaleString("vi-VN")))),
  ];
}

function backupStatus(backups) {
  const open = { label: "Mở", go: "admin/backups" };
  const enabled = backups.destinations.filter((item) => item.enabled);
  if (!enabled.length) return adminStatus("bad", "Chưa có bản sao lưu", "Hỏng ổ là mất ảnh. Hãy bật ít nhất một chỗ sao lưu.", open);
  const last = enabled.map((item) => item.last_success_at).filter(Boolean).sort().pop();
  if (!last) return adminStatus("warn", "Chưa sao lưu lần nào", "Bấm Sao lưu ngay để chạy lần đầu.", open);
  const broken = enabled.find((item) => !item.ready);
  if (broken) return adminStatus("warn", destinationNames[broken.name] + " chưa sẵn sàng", backupProblems[broken.problem] || broken.problem, open);
  const late = enabled.find((item) => !item.last_success_at || Date.now() - new Date(item.last_success_at).getTime() > 36 * 3600 * 1000);
  if (late) return adminStatus("warn", destinationNames[late.name] + " lâu rồi chưa sao lưu", late.last_success_at ? "Lần gần nhất: " + timeAgo(late.last_success_at) : "Chưa có bản nào ở đây.", open);
  if (!backups.schedule.enabled) return adminStatus("warn", "Sao lưu tự động đang tắt", "Lần gần nhất: " + timeAgo(last), open);
  return adminStatus("ok", "Đã sao lưu " + timeAgo(last), enabled.map((item) => destinationNames[item.name]).join(" và "), open);
}

// ---------------------------------------------------------------- drives

function drivesPage([data, settings]) {
  const several = data.drives.length > 1;
  return [
    ...data.detected.map(detectedCard),
    ...data.drives.map((drive) => driveCard(drive, several)),
    several ? balancerCard(data) : null,
    several ? adminCard("Tuỳ chỉnh", settingRows(["strategy", "balance", "balance_threshold_percent", "balance_mb_per_second", "balance_night_only"], settings)) : null,
    several ? null : adminCard("Thêm ổ mới",
      adminNote("Cắm SSD hoặc USB vào máy chủ, rồi chạy lệnh dưới trên máy đó. Ổ sẽ tự hiện ở đây để bạn bấm Thêm."),
      el("code", { class: "secret", text: "sudo make add-drive" }),
      adminNote("Có từ hai ổ trở lên, máy chủ tự chia đều ảnh giữa các ổ.")),
  ];
}

function detectedCard(drive) {
  if (drive.problem) {
    return adminCard("Thư mục " + drive.name + " chưa dùng được", adminNote((driveProblems[drive.problem] || drive.problem) + (drive.known_as ? " (" + drive.known_as + ")" : "") + "."));
  }
  return adminCard("Ổ mới: " + drive.name,
    el("p", { text: driveSize(drive.total_bytes) + ", còn trống " + driveSize(drive.free_bytes) + "." }),
    adminNote("Dữ liệu có sẵn trên ổ được giữ nguyên."),
    adminButton("Thêm ổ này", (button) => adminDo(button, () => adminChange("drives", "POST", { name: drive.name }), "Đã thêm ổ"), "primary"));
}

function driveCard(drive, several) {
  const path = "drives/" + encodeURIComponent(drive.name);
  const setState = (state, done) => (button) => adminDo(button, () => adminChange(path + "/state", "PUT", { state }), done);
  const used = drive.total_bytes ? drive.used_bytes / drive.total_bytes : 0;
  const full = drive.online && drive.free_bytes <= drive.floor_bytes;
  const state = drive.online ? (full && drive.state === "active" ? "Đã đầy, không nhận thêm ảnh" : driveStates[drive.state]) : driveProblems[drive.problem] || drive.problem;
  const buttons = [];
  if (drive.online) {
    if (several && drive.state === "active") buttons.push(adminButton("Ngừng nhận ảnh", setState("read_only", "Ổ này chỉ còn giữ ảnh cũ")));
    if (drive.state !== "active") buttons.push(adminButton(drive.state === "draining" ? "Thôi, giữ ổ lại" : "Nhận ảnh trở lại", setState("active", "Ổ này nhận ảnh trở lại")));
    buttons.push(adminButton("Đo tốc độ", async (button) => {
      button.textContent = "Đang đo…";
      const speed = await adminDo(button, () => adminChange(path + "/test", "POST"));
      if (speed) {
        openSheet("Tốc độ " + driveName(drive.name), adminFacts(
          adminFact("Ghi", Math.round(speed.write_mbps) + " MB/giây"),
          adminFact("Đọc", Math.round(speed.read_mbps) + " MB/giây")),
        adminNote("Dữ liệu ghi thử đọc lại đúng từng byte. File thử đã được xoá."));
      }
      button.textContent = "Đo tốc độ";
    }));
    if (drive.name !== "main" && several) {
      if (drive.state !== "draining") {
        buttons.push(adminButton("Gỡ ổ", async (button) => {
          if (await askConfirm("Gỡ ổ " + drive.name + "?", "Máy chủ chuyển " + drive.files.toLocaleString("vi-VN") + " ảnh (" + driveSize(drive.file_bytes) + ") sang các ổ khác trước. Ảnh vẫn xem được trong lúc chuyển. Đừng rút ổ cho tới khi trang này báo rút được.", "Chuyển ảnh đi")) {
            setState("draining", "Đang chuyển ảnh đi")(button);
          }
        }, "secondary danger-text"));
      } else if (drive.files === 0) {
        buttons.unshift(adminButton("Hoàn tất gỡ ổ", async (button) => {
          const answer = await adminDo(button, () => adminChange(path + "/release", "POST"));
          if (answer === null) {
            openSheet("Có thể rút ổ " + drive.name, el("p", { text: "Ổ không còn ảnh nào và máy chủ đã ngừng dùng nó." }),
              adminNote("Trên máy chủ, chạy lệnh này rồi hãy rút:"), el("code", { class: "secret", text: 'sudo make add-drive DRIVE_ARGS="--remove ' + drive.name + '"' }));
          }
        }, "primary"));
      }
    }
  } else if (drive.name !== "main" && drive.files === 0) {
    buttons.push(adminButton("Bỏ ổ này", async (button) => {
      if (await askConfirm("Bỏ ổ " + drive.name + "?", "Ổ này không chứa ảnh nào.", "Bỏ ổ")) adminDo(button, () => adminChange(path, "DELETE"), "Đã bỏ ổ");
    }, "secondary danger-text"));
  }
  return adminCard(driveName(drive.name),
    el("p", { class: drive.online ? (full ? "admin-warn" : "muted") : "admin-bad", text: state }),
    drive.online ? adminBar(used, full ? "bad" : used > 0.85 ? "warn" : "", "Đã dùng") : null,
    adminFacts(
      drive.online ? adminFact("Còn trống", driveSize(drive.free_bytes) + " / " + driveSize(drive.total_bytes)) : null,
      adminFact(drive.state === "draining" ? "Còn phải chuyển" : "Ảnh trên ổ", drive.files.toLocaleString("vi-VN") + " mục, " + driveSize(drive.file_bytes))),
    drive.online ? null : adminNote("Cắm lại ổ là dùng tiếp được ngay, không cần làm gì thêm."),
    adminButtons(...buttons));
}

function balancerCard(data) {
  const { balancer } = data;
  const running = balancer.state !== "idle";
  const control = (run, done) => (button) => adminDo(button, () => adminChange("balancer", "POST", { run }), done);
  return adminCard("Chia đều giữa các ổ",
    el("p", { text: running
      ? (balancer.state === "draining" ? "Đang chuyển hết ảnh khỏi " : "Đang chuyển bớt ảnh từ ") + driveName(balancer.from) + " sang " + driveName(balancer.to) + "."
      : balancer.spread_percent < 1 ? "Các ổ đang đều nhau." : "Các ổ đang lệch nhau " + balancer.spread_percent.toLocaleString("vi-VN", { maximumFractionDigits: 1 }) + "%." }),
    running && balancer.file_bytes ? adminBar(balancer.done_bytes / balancer.file_bytes, "", "File đang chuyển") : null,
    adminFacts(
      balancer.moved_files ? adminFact(running ? "Đã chuyển" : "Lần gần nhất đã chuyển", balancer.moved_files.toLocaleString("vi-VN") + " mục, " + driveSize(balancer.moved_bytes)) : null,
      balancer.last_error ? adminFact("Lỗi gần nhất", balancer.last_error, "warn") : null),
    adminNote("Mỗi ảnh được chép sang ổ mới, so lại từng byte, rồi bản cũ mới bị xoá."),
    adminButtons(running ? adminButton("Dừng", control(false, "Đã dừng")) : adminButton("Chia đều ngay", control(true, "Bắt đầu chia đều"))));
}

// ---------------------------------------------------------------- backups

function backupsPage(data) {
  const working = data.worker_seen_at && Date.now() - new Date(data.worker_seen_at).getTime() < 3 * 60000;
  const running = data.jobs.filter((job) => job.state === "queued" || job.state === "running");
  const ended = data.jobs.filter((job) => !running.includes(job)).slice(0, 15);
  return [
    working ? null : adminCard("Bộ phận sao lưu chưa chạy", adminNote("Trên máy chủ, chạy lại make tailnet-up. Sao lưu sẽ không chạy cho tới lúc đó.")),
    ...running.map(jobCard),
    ...data.destinations.map((item) => destinationCard(item, data, running)),
    scheduleCard(data.schedule),
    ended.length ? adminCard("Các lần gần đây", el("ul", { class: "admin-facts" }, ended.map((job) => el("li", {},
      el("span", {}, (job.kind === "verify" ? "Kiểm tra " : "Sao lưu vào ") + destinationNames[job.destination],
        job.error_code ? el("span", { class: "admin-bad small admin-block", text: backupProblems[job.error_code] || job.error_code }) : null),
      el("span", { class: job.state === "failed" ? "admin-bad" : "muted", text: (job.state === "succeeded" ? "Xong, " + (job.kind === "backup" ? "thêm " + driveSize(job.added_bytes) + ", " : "") : job.state === "failed" ? "Lỗi, " : "Đã dừng, ") + timeAgo(job.finished_at || job.created_at) }))))) : null,
  ];
}

function jobCard(job) {
  const title = (job.kind === "verify" ? "Đang kiểm tra " : "Đang sao lưu vào ") + destinationNames[job.destination];
  return adminCard(job.state === "queued" ? "Đang chờ: " + destinationNames[job.destination] : title,
    el("p", { class: "muted", text: backupSteps[job.step] || "Đang chuẩn bị" }),
    job.total_bytes ? adminBar(job.done_bytes / job.total_bytes, "", title) : null,
    job.total_bytes ? adminNote(driveSize(job.done_bytes) + " / " + driveSize(job.total_bytes)) : null,
    adminButtons(adminButton("Dừng", (button) => adminDo(button, () => adminChange("backups/jobs/" + job.id, "DELETE"), "Đang dừng"))));
}

function destinationCard(item, data, running) {
  const folder = item.name === "folder";
  const path = "backups/destinations/" + item.name;
  const busy = running.some((job) => job.destination === item.name);
  const start = (kind, done) => (button) => adminDo(button, () => adminChange("backups/jobs", "POST", { kind, destination: item.name }), done);
  const box = el("input", { type: "checkbox", role: "switch", checked: item.enabled, onchange: () => adminDo(box, () => adminChange(path, "PUT", { enabled: box.checked, location: item.location }), "Đã lưu") });
  const chosen = data.locations.find((location) => location.name === item.location);
  return adminCard("",
    el("label", { class: "switch-row admin-title" }, el("span", { text: destinationNames[item.name] }), box),
    item.enabled && !item.ready ? el("p", { class: "admin-warn", text: backupProblems[item.problem] || item.problem || "Đang kiểm tra…" }) : null,
    !folder && !item.ready ? [adminNote("Kết nối một lần trên máy chủ. Lệnh dưới mở trang đăng nhập Google:"), el("code", { class: "secret", text: "make connect-google-drive" })] : null,
    folder && data.locations.length ? el("ul", { class: "admin-rows" }, el("li", {}, el("button", { class: "admin-row", onclick: async () => {
      const next = await askAdminChoice("Sao lưu vào ổ nào?", data.locations.map((location) => ({
        label: (location.name || "Thư mục sao lưu mặc định") + (location.problem ? " · " + (backupProblems[location.problem] || driveProblems[location.problem] || location.problem) : " · còn trống " + driveSize(location.free_bytes)),
        value: location.name, checked: location.name === item.location,
      })));
      if (next !== undefined && next !== item.location) adminDo(null, () => adminChange(path, "PUT", { enabled: item.enabled, location: next }), "Đã đổi ổ sao lưu");
    } }, el("span", { class: "admin-setting" }, el("span", { text: "Ổ dùng để sao lưu" }), el("span", { class: "muted small", text: "Nên khác với các ổ chứa ảnh." })),
    el("span", { class: "admin-value", text: item.location || (chosen ? "Mặc định" : "Chưa chọn") }), iconNode("forward")))) : null,
    adminFacts(
      adminFact("Sao lưu gần nhất", item.last_success_at ? timeAgo(item.last_success_at) : "Chưa có", item.enabled && !item.last_success_at ? "warn" : ""),
      item.snapshots ? adminFact("Số bản đang giữ", String(item.snapshots)) : null,
      item.last_verified_at ? adminFact("Kiểm tra gần nhất", timeAgo(item.last_verified_at)) : null,
      item.enabled && item.next_run_at ? adminFact("Lần tới", fullFormat.format(new Date(item.next_run_at))) : null,
      item.used_bytes ? adminFact("Đang chiếm", driveSize(item.used_bytes)) : null,
      item.free_bytes ? adminFact("Còn trống", driveSize(item.free_bytes)) : null),
    item.enabled && !busy ? adminButtons(
      adminButton("Sao lưu ngay", start("backup", "Bắt đầu sao lưu"), "primary"),
      item.snapshots ? adminButton("Kiểm tra bản sao lưu", start("verify", "Bắt đầu kiểm tra")) : null) : null);
}

function scheduleCard(schedule) {
  const save = (change) => adminDo(null, () => adminChange("backups/schedule", "PUT", { ...schedule, ...change }), "Đã lưu lịch");
  const box = el("input", { type: "checkbox", role: "switch", checked: schedule.enabled, onchange: () => save({ enabled: box.checked }) });
  const pad = (number) => String(number).padStart(2, "0");
  const number = (title, text, key, unit, min, max) => el("li", {}, el("button", { class: "admin-row", onclick: async () => {
    const next = await askAdminNumber({ title, text, value: schedule[key], unit, min, max });
    if (next !== undefined) save({ [key]: Math.round(next) });
  } }, el("span", { class: "admin-setting" }, el("span", { text: title }), el("span", { class: "muted small", text })),
  el("span", { class: "admin-value", text: key === "upload_limit_kbps" && !schedule[key] ? "Không giới hạn" : schedule[key].toLocaleString("vi-VN") + " " + unit }), iconNode("forward")));
  return adminCard("Lịch sao lưu",
    el("ul", { class: "admin-rows" },
      el("li", {}, el("label", { class: "switch-row" }, el("span", { class: "admin-setting" }, el("span", { text: "Tự sao lưu mỗi ngày" }), el("span", { class: "muted small", text: "Máy tắt đúng giờ đó thì chạy bù khi bật lại." })), box)),
      el("li", {}, el("label", { class: "switch-row" }, el("span", { text: "Giờ chạy" }),
        el("input", { type: "time", class: "admin-time", required: true, value: pad(schedule.hour) + ":" + pad(schedule.minute), onchange: (event) => {
          if (!event.target.value) return;
          const [hour, minute] = event.target.value.split(":").map(Number);
          event.target.blur();
          save({ hour, minute });
        } }))),
      number("Giữ bản hằng ngày", "Mỗi ngày một bản, giữ lại các ngày gần nhất.", "keep_daily", "bản", 1, 3650),
      number("Giữ bản hằng tuần", "Mỗi tuần giữ lại một bản.", "keep_weekly", "bản", 1, 520),
      number("Giữ bản hằng tháng", "Mỗi tháng giữ lại một bản.", "keep_monthly", "bản", 1, 120),
      number("Giới hạn tốc độ tải lên", "Để sao lưu không chiếm hết mạng nhà. 0 là không giới hạn.", "upload_limit_kbps", "KB/giây", 0, 10000000)));
}

// ---------------------------------------------------------------- people

function peoplePage(data) {
  return [
    adminCard("", el("ul", { class: "admin-rows" }, data.people.map((person) => el("li", {}, el("button", { class: "admin-row", onclick: () => openPerson(person) },
      el("span", { class: "admin-setting" },
        el("span", { text: (person.name || person.email) + (person.me ? " (bạn)" : "") }),
        el("span", { class: "muted small", text: person.photos.toLocaleString("vi-VN") + " mục, " + driveSize(person.bytes) + (person.quota_bytes ? " / " + driveSize(person.quota_bytes) : "") })),
      el("span", { class: person.state === "active" ? "admin-value" : "admin-value admin-bad", text: person.state === "active" ? (person.role === "admin" ? "Quản trị" : "") : "Đã khoá" }), iconNode("forward")))))),
    adminButton("Thêm người", addPerson, "primary"),
    adminNote("Bạn quản lý được tài khoản, nhưng không xem được ảnh riêng của người khác."),
  ];
}

function showPassword(title, password) {
  openSheet(title,
    el("p", { text: "Gửi mật khẩu này cho người đó. Mật khẩu chỉ hiện một lần." }),
    el("code", { class: "secret", text: password }),
    el("button", { class: "primary", onclick: async () => {
      try {
        await navigator.clipboard.writeText(password);
        toast("Đã chép");
      } catch {
        toast("Không chép được. Hãy chọn và chép tay.");
      }
    } }, "Sao chép"));
}

async function addPerson(button) {
  const email = await askText("Thêm người", "Email dùng để đăng nhập", "", "ten@example.com");
  if (!email) return;
  const made = await adminDo(button, () => adminChange("people", "POST", { email, role: "member" }));
  if (made) showNewAccount({ email, password: made.password });
}

// showNewAccount hands over everything a new phone needs in one message.
function showNewAccount(account) {
  if (!TAILNET_HOST.test(location.hostname)) {
    showPassword("Đã tạo tài khoản", account.password);
    return;
  }
  const invite = el("input", { type: "text", autocomplete: "off", autocapitalize: "off", spellcheck: "false", placeholder: "tskey-auth-…" });
  const problem = el("p", { class: "error", role: "alert" });
  openSheet("Đã tạo tài khoản",
    el("p", { text: "Gửi một tin nhắn có link cài, email và mật khẩu. Mật khẩu chỉ hiện một lần." }),
    adminFacts(adminFact("Email", account.email)),
    el("code", { class: "secret", text: account.password }),
    el("label", { text: "Mã vào mạng Tailscale (nếu máy này chưa ở trong mạng)" }, invite),
    problem,
    el("button", { class: "primary", onclick: () => shareInvite(invite.value.trim(), problem, account) }, "Gửi link cài đặt"));
}

function openPerson(person) {
  const path = "people/" + person.id;
  const name = person.name || person.email;
  const act = (action, done) => adminDo(null, () => adminChange(path + "/" + action, "POST"), done);
  const confirmThen = (title, text, label, work) => async () => {
    if (await askConfirm(title, text, label)) work();
  };
  openSheet(name,
    adminFacts(
      person.name ? adminFact("Email", person.email) : null,
      adminFact("Ảnh và video", person.photos.toLocaleString("vi-VN") + ", " + driveSize(person.bytes)),
      adminFact("Hạn mức", person.quota_bytes ? driveSize(person.quota_bytes) : "Không giới hạn"),
      adminFact("Thiết bị đang đăng nhập", String(person.devices)),
      adminFact("Khoá gửi ảnh", String(person.upload_keys)),
      adminFact("Xác thực 2 bước", person.mfa ? "Đang bật" : "Tắt")),
    menu([
      { label: "Đổi hạn mức", icon: "edit", action: async () => {
        const next = await askAdminNumber({ title: "Hạn mức của " + name, text: "Người này không gửi thêm được khi đã dùng hết.", value: person.quota_bytes ? person.quota_bytes / 1e9 : "", unit: "GB", min: 1, max: 100000, reset: person.quota_bytes ? "Bỏ giới hạn" : "" });
        if (next !== undefined) adminDo(null, () => adminChange(path + "/quota", "PUT", { bytes: next === null ? null : Math.round(next * 1e9) }), "Đã lưu hạn mức");
      } },
      { label: person.role === "admin" ? "Thôi quyền quản trị" : "Cho làm quản trị", icon: "person", action: confirmThen(
        person.role === "admin" ? "Bỏ quyền quản trị của " + name + "?" : "Cho " + name + " làm quản trị?",
        person.role === "admin" ? "Người này không mở được trang quản trị nữa." : "Người này sẽ đổi được mọi thứ trên trang này, kể cả tài khoản của bạn.", person.role === "admin" ? "Bỏ quyền" : "Cho làm quản trị",
        () => adminDo(null, () => adminChange(path + "/role", "PUT", { role: person.role === "admin" ? "member" : "admin" }), "Đã đổi quyền")) },
      { label: "Đặt lại mật khẩu", icon: "lock", action: confirmThen("Đặt lại mật khẩu của " + name + "?", "Mật khẩu cũ hết dùng được và mọi thiết bị bị đăng xuất.", "Đặt lại", async () => {
        const made = await act("reset-password");
        if (made) showPassword("Mật khẩu mới của " + name, made.password);
      }) },
      person.mfa ? { label: "Tắt xác thực 2 bước", icon: "phone", action: confirmThen("Tắt xác thực 2 bước của " + name + "?", "Dùng khi người đó mất điện thoại. Mọi thiết bị bị đăng xuất.", "Tắt", () => act("reset-mfa", "Đã tắt xác thực 2 bước")) } : null,
      person.devices ? { label: "Đăng xuất mọi thiết bị", icon: "leave", action: confirmThen("Đăng xuất mọi thiết bị của " + name + "?", "Người này phải đăng nhập lại.", "Đăng xuất", () => act("sign-out", "Đã đăng xuất")) } : null,
      person.upload_keys ? { label: "Thu hồi khoá gửi ảnh", icon: "close", action: confirmThen("Thu hồi mọi khoá gửi ảnh của " + name + "?", "Phím tắt Family Cloud của người này ngừng chạy cho tới khi cài lại.", "Thu hồi", () => act("remove-keys", "Đã thu hồi")) } : null,
      person.state === "active"
        ? { label: "Khoá tài khoản", icon: "minus", destructive: true, action: confirmThen("Khoá tài khoản " + name + "?", "Người này không đăng nhập được nữa. Ảnh vẫn còn nguyên và có thể mở khoá lại.", "Khoá", () => act("disable", "Đã khoá tài khoản")) }
        : { label: "Mở khoá tài khoản", icon: "restore", action: () => act("enable", "Đã mở khoá") },
    ]));
}

// ---------------------------------------------------------------- settings

function settingsPage(data) {
  return [
    adminCard("Nhận ảnh", settingRows(["uploads_paused", "minimum_free_gb", "concurrent_uploads", "concurrent_uploads_per_user"], data)),
    adminCard("Ảnh đã xoá", settingRows(["trash_retention_days"], data)),
    adminNote("Mọi thay đổi có hiệu lực ngay, không cần khởi động lại."),
  ];
}

// ---------------------------------------------------------------- debug

function debugPage([uploads, check, settings, events]) {
  return [
    adminCard("Ảnh gửi lên bị lỗi", uploads.uploads.length
      ? el("ul", { class: "admin-list" }, uploads.uploads.map(uploadRow))
      : adminNote("Không có ảnh nào bị lỗi.")),
    checkCard(check),
    adminCard("Ảnh xem trước", adminNote("Dùng khi ảnh trong thư viện bị trắng hoặc sai ngày. Máy chủ đọc lại mọi ảnh gốc và tạo bản xem trước còn thiếu."),
      adminButtons(adminButton("Đọc lại mọi ảnh", async (button) => {
        if (!(await askConfirm("Đọc lại mọi ảnh?", "Máy chủ sẽ bận hơn một lúc. Ảnh gốc không đổi.", "Bắt đầu"))) return;
        const answer = await adminDo(button, () => adminChange("previews", "POST"));
        if (answer) toast("Đang đọc lại " + answer.photos.toLocaleString("vi-VN") + " mục");
      }))),
    logsCard(settings),
    adminCard("Khởi động lại máy chủ", adminNote("Mất vài giây. Ảnh đang gửi dở sẽ tự gửi tiếp."),
      adminButtons(adminButton("Khởi động lại", async (button) => {
        if (!(await askConfirm("Khởi động lại máy chủ?", "Mọi người mất kết nối vài giây.", "Khởi động lại"))) return;
        await adminDo(button, () => adminChange("restart", "POST"), "Đang khởi động lại…");
      }, "secondary danger-text"))),
    adminCard("Lịch sử thay đổi", events.events.length ? el("ul", { class: "admin-facts" }, events.events.map((event) => {
      const detail = event.detail.drive ? driveName(event.detail.drive) : event.detail.destination ? destinationNames[event.detail.destination]
        : event.detail.settings ? Object.keys(event.detail.settings).map((key) => (adminSettings[key] || { title: key }).title).join(", ") : "";
      return el("li", {}, el("span", {}, (eventNames[event.action] || event.action) + (detail ? ": " + detail : ""), el("span", { class: "muted small admin-block", text: event.actor })), el("span", { class: "muted", text: timeAgo(event.at) }));
    })) : adminNote("Chưa có thay đổi nào.")),
  ];
}

function uploadRow(upload) {
  const path = "uploads/" + upload.id;
  const failed = upload.state === "failed";
  const complete = upload.received_bytes >= upload.bytes;
  return el("li", {},
    el("strong", { text: upload.owner }),
    el("p", { class: "muted small", text: (upload.media_type.startsWith("video/") ? "Video, " : "Ảnh, ") + driveSize(upload.bytes) + ", " + timeAgo(upload.updated_at) }),
    el("p", { class: "small", text: failed ? "Lỗi: " + (upload.error_code || "không rõ") : upload.state === "quarantined" ? "Bị giữ lại: " + upload.error_code : "Đứng yên, đã nhận " + driveSize(upload.received_bytes) }),
    adminButtons(
      failed && complete ? adminButton("Thử lại", (button) => adminDo(button, () => adminChange(path + "/retry", "POST"), "Đang kiểm tra lại")) : null,
      adminButton("Xoá", async (button) => {
        if (await askConfirm("Xoá ảnh lỗi này?", "Phần đã nhận trên máy chủ bị xoá hẳn. Người gửi có thể gửi lại từ điện thoại.", "Xoá")) adminDo(button, () => adminChange(path, "DELETE"), "Đã xoá");
      }, "secondary danger-text")));
}

function checkCard(check) {
  const start = (button) => adminDo(button, () => adminChange("check", "POST"), "Bắt đầu kiểm tra");
  const bad = check.missing + check.wrong_size + check.wrong_hash;
  let result = "Kiểm tra từng file gốc để xác nhận file còn tồn tại, đúng dung lượng và khớp mã SHA-256.";
  if (check.running) result = "Đã xem " + check.done.toLocaleString("vi-VN") + " / " + check.total.toLocaleString("vi-VN") + " mục.";
  else if (check.error === "stopped") result = "Đã dừng giữa chừng.";
  else if (check.error) result = "Không kiểm tra hết được. Xem nhật ký.";
  else if (check.finished_at) result = bad ? bad + " mục có vấn đề. Hãy khôi phục từ bản sao lưu." : (check.offline ? "Không thấy lỗi ở " + (check.done - check.offline).toLocaleString("vi-VN") + " mục đã xem được." : "Cả " + check.done.toLocaleString("vi-VN") + " mục đều đủ file.");
  return adminCard("Kiểm tra file ảnh",
    el("p", { class: check.finished_at && bad ? "admin-bad" : "muted", text: result }),
    check.running && check.total ? adminBar(check.done / check.total, "", "Kiểm tra file") : null,
    adminFacts(
      check.missing ? adminFact("Thiếu file", String(check.missing), "bad") : null,
      check.wrong_size ? adminFact("Sai dung lượng", String(check.wrong_size), "bad") : null,
      check.wrong_hash ? adminFact("Sai mã kiểm tra", String(check.wrong_hash), "bad") : null,
      check.offline ? adminFact("Nằm trên ổ chưa cắm", String(check.offline), "warn") : null),
    check.problems.length ? el("details", {}, el("summary", { text: "Mã các mục có vấn đề" }), el("pre", { class: "secret", text: check.problems.map((item) => item.asset + " · " + driveName(item.drive)).join("\n") })) : null,
    adminButtons(check.running ? adminButton("Dừng", (button) => adminDo(button, () => adminChange("check", "DELETE"))) : adminButton(check.finished_at ? "Kiểm tra lại" : "Kiểm tra", start)));
}

const logLevels = { DEBUG: "Tất cả", INFO: "Thông tin", WARN: "Cảnh báo", ERROR: "Lỗi" };

function logsCard(settings) {
  const list = el("div", { class: "admin-log", tabindex: "0", "aria-label": "Nhật ký" });
  const load = async () => {
    try {
      const { lines } = await adminGet("logs?level=" + admin.logLevel + "&q=" + encodeURIComponent(admin.logSearch));
      list.replaceChildren(...(lines.length ? lines.map((line) => el("div", { class: "admin-line admin-line-" + line.level.toLowerCase() },
        el("span", { class: "muted", text: timeFormat.format(new Date(line.time)) + " " }), el("strong", { text: line.message }), line.details ? el("span", { text: " " + line.details }) : null)) : [adminNote("Không có dòng nào.")]));
    } catch (error) {
      handleError(error, list);
    }
  };
  let typing = null;
  const search = el("input", { type: "search", placeholder: "Tìm trong nhật ký", "aria-label": "Tìm trong nhật ký", oninput: () => {
    admin.logSearch = search.value;
    clearTimeout(typing);
    typing = setTimeout(load, 300);
  } });
  search.value = admin.logSearch;
  const level = el("select", { "aria-label": "Mức nhật ký", onchange: () => {
    admin.logLevel = level.value;
    load();
  } }, Object.entries(logLevels).map(([value, label]) => el("option", { value, selected: value === admin.logLevel, text: label })));
  load();
  return adminCard("Nhật ký", el("div", { class: "admin-log-tools" }, search, level), list,
    settingRows(["debug_log"], settings),
    adminButtons(adminButton("Tải lại", load), adminButton("Tải file gỡ lỗi", saveDebugBundle)));
}

async function saveDebugBundle(button) {
  button.disabled = true;
  try {
    const blob = await (await adminFetch("debug-bundle", "GET")).blob();
    const file = new File([blob], "family-cloud-debug.json", { type: "application/json" });
    if (navigator.maxTouchPoints > 0 && navigator.canShare && navigator.canShare({ files: [file] })) {
      await navigator.share({ files: [file] });
    } else {
      const link = el("a", { href: URL.createObjectURL(blob), download: file.name });
      link.click();
      setTimeout(() => URL.revokeObjectURL(link.href), 60000);
    }
  } catch (error) {
    if (error.name !== "AbortError") handleError(error);
  }
  button.disabled = false;
}

// ---------------------------------------------------------------- page

const adminPages = {
  "": { load: () => adminGet("overview"), build: overviewPage, every: 5000 },
  drives: { load: () => Promise.all([adminGet("drives"), adminGet("settings")]), build: drivesPage, every: 2000 },
  backups: { load: () => adminGet("backups"), build: backupsPage, every: 2000 },
  people: { load: () => adminGet("people"), build: peoplePage },
  settings: { load: () => adminGet("settings"), build: settingsPage },
  debug: { load: () => Promise.all([adminGet("uploads"), adminGet("check"), adminGet("settings"), adminGet("events")]), build: debugPage, every: 5000 },
};

function openAdmin(section) {
  const known = adminPages[section] ? section : "";
  clearInterval(admin.timer);
  admin.section = known;
  admin.shown = "";
  const current = adminSections.find((item) => item.id === known);
  const link = (id, label, hint, icon) => el("li", {}, el("button", { class: "row-button", "aria-current": id === known ? "page" : null, onclick: () => go(id ? "admin/" + id : "admin") },
    iconNode(icon), el("span", { class: "row-label" }, el("span", { text: label }), hint ? el("span", { class: "muted small admin-block", text: hint }) : null), iconNode("forward")));
  admin.page = el("div", { class: "admin-page" }, el("p", { class: "empty", text: "Đang tải…" }));
  $("view-admin").replaceChildren(
    el("div", { class: "view-head" },
      el("div", { class: "head-text" },
        el("button", { class: "back", onclick: () => go(known ? "admin" : "settings") }, iconNode("back"), el("span", { text: known ? "Quản trị" : "Cài đặt" })),
        el("h1", { text: current ? current.label : "Quản trị" }))),
    el("div", { class: "admin-layout" + (known ? "" : " admin-home") },
      el("nav", { class: "admin-nav", "aria-label": "Quản trị" }, el("ul", { class: "rows" },
        link("", "Tổng quan", "", "info"), adminSections.map((item) => link(item.id, item.label, item.hint, item.icon)))),
      admin.page,
    ));
  refreshAdmin(true);
  const { every } = adminPages[known];
  if (every) admin.timer = setInterval(() => refreshAdmin(false), every);
}

function closeAdmin() {
  clearInterval(admin.timer);
  admin.turn++;
  admin.page = null;
  $("view-admin").replaceChildren();
}

// refreshAdmin redraws the page when something changed, but never under a
// field, a list or a sheet the person is using.
async function refreshAdmin(now) {
  const { page } = admin;
  if (!page || $("view-admin").hidden) return;
  const busy = () => document.hidden || !$("sheet-backdrop").hidden || page.querySelector("details[open]") || (page.contains(document.activeElement) && document.activeElement.matches("input, select, .admin-log"));
  if (!now && busy()) return;
  const turn = ++admin.turn;
  const { load, build } = adminPages[admin.section];
  try {
    const data = await load();
    if (turn !== admin.turn) return;
    const seen = JSON.stringify(data);
    if (!now && (seen === admin.shown || busy())) return;
    const top = window.scrollY;
    page.replaceChildren(...build(data).flat().filter(Boolean));
    admin.shown = seen;
    window.scrollTo(0, top);
  } catch (error) {
    if (turn !== admin.turn) return;
    if (error.code === "not_found") {
      go("settings");
      return;
    }
    if (error instanceof SignedOut || admin.shown) {
      if (error instanceof SignedOut || now) handleError(error);
      return;
    }
    page.replaceChildren(el("p", { class: "empty", text: navigator.onLine ? error.message : "Không có mạng. Đang thử lại…" }));
  }
}
