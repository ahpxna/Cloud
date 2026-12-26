"use strict";

// Opened before Tailscale is on, so it lives on a public site. It knows no
// family: the address comes after the # of the link, which browsers never send.
//   #h=<machine>.<tailnet>.ts.net&i=<Tailscale invite link, optional>
const APP_STORE = "https://apps.apple.com/app/tailscale/id1470499037";
const STORE = "setup-step";

const link = new URLSearchParams(location.hash.slice(1));
const host = /^[a-z0-9-]+\.[a-z0-9-]+\.ts\.net$/.test(link.get("h") || "") ? link.get("h") : "";
const invite = /^https:\/\/login\.tailscale\.com\/\S+$/.test(link.get("i") || "") ? link.get("i") : "";

const screens = {
  install: {
    title: "Tải Tailscale",
    text: "Tailscale là đường riêng vào kho ảnh nhà mình. Tải xong thì quay lại đây.",
    action: "Mở App Store", href: APP_STORE, skip: "Đã có Tailscale",
  },
  invite: {
    title: "Vào mạng gia đình",
    text: "Đăng nhập rồi bấm nhận lời mời. Nhớ tài khoản vừa dùng cho bước sau.",
    action: "Nhận lời mời", href: invite, skip: "Đã nhận rồi",
  },
  connect: {
    title: "Bật Tailscale",
    text: "Bấm nút dưới, chọn Mở, đăng nhập và bật kết nối. iPhone hỏi thì chọn Cho phép. Quay lại đây, trang sẽ tự chuyển tiếp.",
    action: "Mở Tailscale", href: APP_STORE,
  },
};
const order = ["install", ...(invite ? ["invite"] : []), "connect"];

const $ = (id) => document.getElementById(id);
let step = order.includes(sessionStorage.getItem(STORE)) ? sessionStorage.getItem(STORE) : order[0];
let opened = false;
let asking = false;

function draw() {
  const screen = screens[step];
  $("count").textContent = "Bước " + (order.indexOf(step) + 1) + "/" + order.length;
  $("title").textContent = screen.title;
  $("text").textContent = screen.text;
  $("go").textContent = screen.action;
  $("go").href = screen.href;
  $("go").hidden = false;
  $("skip").textContent = screen.skip || "";
  $("skip").hidden = !screen.skip;
  $("waiting").hidden = step !== "connect";
}

function next() {
  step = order[Math.min(order.indexOf(step) + 1, order.length - 1)];
  opened = false;
  sessionStorage.setItem(STORE, step);
  draw();
}

// The family server answers only inside the tailnet.
async function knock() {
  if (asking || document.hidden) return;
  asking = true;
  const patience = new AbortController();
  const timer = setTimeout(() => patience.abort(), 6000);
  try {
    await fetch("https://" + host + "/livez", { mode: "no-cors", cache: "no-store", credentials: "omit", signal: patience.signal });
    sessionStorage.removeItem(STORE);
    location.replace("https://" + host + "/app/#setup");
  } catch {
    // Not connected yet.
  } finally {
    clearTimeout(timer);
    asking = false;
  }
}

// Another invitation opened in the same tab only changes the part after #.
window.addEventListener("hashchange", () => location.reload());

if (host) {
  $("go").addEventListener("click", () => { opened = true; });
  $("skip").addEventListener("click", next);
  const back = () => {
    if (document.hidden) return;
    if (opened && step !== "connect") next();
    knock();
  };
  document.addEventListener("visibilitychange", back);
  window.addEventListener("pageshow", back);
  draw();
  knock();
  setInterval(knock, 2500);
} else {
  $("text").textContent = "Mở trang này bằng link người nhà gửi cho bạn.";
}
