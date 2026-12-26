"use strict";

// Opened before Tailscale is on, so it lives on a public site. It knows no
// family: the address comes after the # of the link, which browsers never send.
//   #h=<machine>.<tailnet>.ts.net
//   &k=<one-time Tailscale key: joins the network without an account>
//   &i=<Tailscale invite link, for someone who has or wants an account>
const APP_STORE = "https://apps.apple.com/app/tailscale/id1470499037";
const STORE = "setup-step";

const link = new URLSearchParams(location.hash.slice(1));
const host = /^[a-z0-9-]+\.[a-z0-9-]+\.ts\.net$/.test(link.get("h") || "") ? link.get("h") : "";
const invite = /^https:\/\/login\.tailscale\.com\/\S+$/.test(link.get("i") || "") ? link.get("i") : "";
const joinKey = /^tskey-auth-[A-Za-z0-9-]+$/.test(link.get("k") || "") ? link.get("k") : "";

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
  join: {
    title: "Vào mạng gia đình",
    text: "Bấm nút dưới để chép mã, rồi chọn Mở. Trong Tailscale: dấu ⋯ góc trên bên phải → Use an auth key → dán mã. iPhone hỏi thì chọn Cho phép, rồi quay lại đây.",
    action: "Chép mã và mở Tailscale", href: APP_STORE,
  },
  connect: {
    title: "Bật Tailscale",
    text: "Bấm nút dưới, chọn Mở, đăng nhập và bật kết nối. iPhone hỏi thì chọn Cho phép. Quay lại đây, trang sẽ tự chuyển tiếp.",
    action: "Mở Tailscale", href: APP_STORE,
  },
};
const order = joinKey ? ["install", "join"] : ["install", ...(invite ? ["invite"] : []), "connect"];
const last = order[order.length - 1];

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
  $("waiting").hidden = step !== last;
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
  $("go").addEventListener("click", () => {
    opened = true;
    if (step === "join") navigator.clipboard.writeText(joinKey).catch(() => { $("text").textContent = "Chép mã này rồi dán vào Tailscale: " + joinKey; });
  });
  $("skip").addEventListener("click", next);
  const back = () => {
    if (document.hidden) return;
    if (opened && step !== last) next();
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
