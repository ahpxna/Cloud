"use strict";

// First-time setup on an iPhone, one button per screen: add the ready-made
// shortcut, let it say hello to this server, then the Home Screen icon.
// scripts/build-shortcut.py makes the shortcut.
const SHORTCUT = { name: "Family Cloud", link: "https://www.icloud.com/shortcuts/de77bcc26bf644d7b82cc3bcd000d766" };
const SETUP_PAGE = "https://ahpxna.github.io/Cloud/";
const SETUP_STORE = "family-setup";
const JOIN_KEY = /^tskey-auth-[A-Za-z0-9-]+$/;
const TAILNET_HOST = /^[a-z0-9-]+\.[a-z0-9-]+\.ts\.net$/;

const setup = { step: "add", key: null, opened: false, sentAt: 0, timer: null, run: 0 };

const setupScreens = {
  add: {
    icon: "share", title: "Gửi ảnh từ nút Chia sẻ", action: "Thêm phím tắt",
    text: "Bấm nút dưới, chọn Thêm phím tắt, rồi quay lại đây.",
  },
  connect: {
    icon: "upload", title: "Kết nối phím tắt", action: "Kết nối",
    text: "iPhone hỏi thì chọn OK, rồi Luôn cho phép.",
  },
  home: {
    icon: "phone", title: "Đưa ra màn hình chính", action: "Tiếp tục",
    text: "Trong Safari, bấm lần lượt các mục dưới. Lần đầu mở biểu tượng Ảnh nhà cần đăng nhập lại.",
  },
  done: {
    icon: "check", title: "Đã cài xong", action: "Mở thư viện",
    text: "Gửi ảnh: app Ảnh → chọn ảnh → Chia sẻ → " + SHORTCUT.name + ". Lần đầu iPhone hỏi vài lần, cứ chọn Luôn cho phép.",
  },
  computer: {
    icon: "phone", title: "Mở trang này trên iPhone", action: "Mở thư viện",
    text: "Phím tắt chỉ cài được trên iPhone hoặc iPad.",
  },
};

function onPhone() {
  return /iPhone|iPad|iPod/.test(navigator.userAgent) || (/Macintosh/.test(navigator.userAgent) && navigator.maxTouchPoints > 1);
}

function saveSetup() {
  const { step, key, opened } = setup;
  sessionStorage.setItem(SETUP_STORE, JSON.stringify({ step, key, opened }));
}

// Safari may drop this page while the Shortcuts app is in front.
function restoreSetup() {
  try {
    const saved = JSON.parse(sessionStorage.getItem(SETUP_STORE));
    return saved && saved.key && setupScreens[saved.step] ? saved : null;
  } catch {
    return null;
  }
}

// The shortcut sends people back to #setup/<key id>, often in a new tab.
function openSetup(arg) {
  const id = arg.split("?")[0];
  setup.run += 1;
  Object.assign(setup, { step: "add", key: null, opened: false, sentAt: 0 }, restoreSetup());
  if (!onPhone()) setup.step = "computer";
  else if (id && (!setup.key || setup.key.id !== id)) Object.assign(setup, { step: "connect", key: { id }, opened: true });
  if (id) setup.sentAt = Date.now();
  drawSetup();
  if (setup.step === "add" && !setup.key) createSetupKey();
  clearInterval(setup.timer);
  setup.timer = setInterval(checkSetup, 2000);
  checkSetup();
}

function closeSetup() {
  clearInterval(setup.timer);
  setup.run += 1;
  sessionStorage.removeItem(SETUP_STORE);
  // A key nobody copied would only fill up the list in Settings.
  if (setup.key && setup.key.code && !setup.opened) dropKey(setup.key.id);
  setup.key = null;
}

function dropKey(id) {
  return api("/v1/auth/upload-keys/" + encodeURIComponent(id), { method: "DELETE" }).catch(() => null);
}

async function createSetupKey() {
  const run = setup.run;
  try {
    const body = await apiJSON("/v1/auth/upload-keys", "POST", { name: /iPad|Macintosh/.test(navigator.userAgent) ? "iPad" : "iPhone" });
    if (run !== setup.run) return void dropKey(body.id);
    setup.key = { id: body.id, code: location.origin + " " + body.upload_key };
    saveSetup();
    drawSetup();
  } catch (error) {
    if (run === setup.run) handleError(error, $("setup-error"));
  }
}

async function renewSetupKey() {
  setup.renewing = true;
  const old = setup.key;
  await createSetupKey();
  if (old && setup.key !== old) dropKey(old.id);
  setup.renewing = false;
}

function drawSetup() {
  const screen = setupScreens[setup.step];
  $("setup-icon").replaceChildren(iconNode(screen.icon));
  $("setup-title").textContent = screen.title;
  $("setup-text").textContent = screen.text;
  const button = $("setup-go");
  button.textContent = screen.action;
  button.href = setupLink();
  button.classList.toggle("disabled", needsCode());
  const steps = ["add", "connect", ...(navigator.standalone ? [] : ["home"]), "done"];
  $("setup-dots").hidden = !steps.includes(setup.step);
  $("setup-dots").replaceChildren(...steps.map((name) => el("span", { class: name === setup.step ? "on" : "" })));
  $("setup-redo").hidden = setup.step !== "connect";
  $("setup-later").hidden = !["add", "connect"].includes(setup.step);
  $("setup-share").hidden = setup.step !== "home";
}

function needsCode() {
  return setup.step === "connect" && !(setup.key && setup.key.code);
}

function setupLink() {
  if (setup.step === "add") return SHORTCUT.link;
  if (setup.step !== "connect") return "#library";
  if (needsCode()) return "#setup";
  // The shortcut keeps the address and key it is given here.
  const query = { name: SHORTCUT.name, input: "text", text: "ket-noi " + setup.key.code };
  // Only Safari can be opened again from outside; the Home Screen app cannot.
  if (!navigator.standalone) query["x-success"] = location.origin + "/app/#setup/" + setup.key.id;
  return "shortcuts://x-callback-url/run-shortcut?" +
    Object.entries(query).map(([name, value]) => name + "=" + encodeURIComponent(value)).join("&");
}

function tapSetup(event) {
  if (needsCode()) {
    event.preventDefault();
    createSetupKey();
    return;
  }
  $("setup-error").textContent = "";
  if (setup.step === "add") {
    setup.opened = true;
    saveSetup();
  } else if (setup.step === "connect") {
    setup.sentAt = Date.now();
  } else if (setup.step === "home") {
    event.preventDefault();
    moveSetup("done");
  }
}

function moveSetup(step) {
  setup.step = step;
  setup.sentAt = 0;
  $("setup-error").textContent = "";
  saveSetup();
  drawSetup();
}

// The shortcut reports "done" even when it failed, so ask the server whether
// the new key was really used.
async function checkSetup() {
  if (document.hidden || setup.step !== "connect") return;
  const run = setup.run;
  try {
    const { upload_keys: keys } = await apiJSON("/v1/auth/upload-keys");
    if (run !== setup.run || setup.step !== "connect") return;
    const key = keys.find((candidate) => candidate.id === setup.key.id);
    if (key && key.last_used_at) moveSetup(navigator.standalone ? "done" : "home");
    else if (setup.sentAt && Date.now() - setup.sentAt > 12000) {
      $("setup-error").textContent = "Chưa kết nối được. Bấm Kết nối lần nữa, hoặc thêm lại phím tắt.";
      // Another tab made the key, so its secret is not here: use a new one.
      if (needsCode() && !setup.renewing) renewSetupKey();
    }
  } catch (error) {
    if (run === setup.run) handleError(error, $("setup-error"));
  }
}

function returnToSetup() {
  if (setup.step === "add" && setup.opened) moveSetup("connect");
  else checkSetup();
}

// A phone that signs in and has never sent a photo is offered setup once.
async function routeAfterLogin() {
  if (onPhone() && parseHash().name === "library") {
    const keys = await apiJSON("/v1/auth/upload-keys").then((body) => body.upload_keys, () => null);
    if (keys && !keys.length) return go("setup");
  }
  route();
}

// ---------------------------------------------------------------- invitations

function inviteLink(host, invite) {
  const field = JOIN_KEY.test(invite) ? "&k=" : "&i=";
  return SETUP_PAGE + "#h=" + host + (invite ? field + encodeURIComponent(invite) : "");
}

// shareInvite sends the setup link, with the new account when there is one. The
// password goes in the message and never in the link.
async function shareInvite(invite, problem, account) {
  problem.textContent = "";
  if (invite && !JOIN_KEY.test(invite) && !invite.startsWith("https://login.tailscale.com/")) {
    problem.textContent = "Mã bắt đầu bằng tskey-auth-, link mời bắt đầu bằng https://login.tailscale.com/";
    return;
  }
  const url = inviteLink(location.hostname, invite);
  let text = "Bấm link này trên iPhone để cài kho ảnh gia đình.";
  if (account) text += "\nEmail: " + account.email + "\nMật khẩu: " + account.password;
  if (navigator.share) {
    await navigator.share({ text, url }).catch(() => null);
    return;
  }
  const message = account ? text + "\n" + url : url;
  await navigator.clipboard.writeText(message).then(() => toast("Đã chép"), () => (problem.textContent = message));
}

const sendInvite = () => shareInvite($("invite-link").value.trim(), $("invite-error"));

document.addEventListener("DOMContentLoaded", () => {
  $("setup-go").addEventListener("click", tapSetup);
  $("setup-redo").addEventListener("click", () => moveSetup("add"));
  $("setup-later").addEventListener("click", () => go("library"));
  $("setup-open").addEventListener("click", () => go("setup"));
  $("invite-send").addEventListener("click", sendInvite);
  $("invite-card").hidden = !TAILNET_HOST.test(location.hostname);
});
