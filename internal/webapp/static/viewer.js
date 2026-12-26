"use strict";

// The full-screen viewer. Slides for the previous, current and next item sit
// side by side on a track that follows the finger. Each shows its thumbnail at
// once, then the server's screen-size preview; the original is fetched only to
// zoom in, or when there is no preview.

const SLIDE_GAP = 24;
const MAX_ZOOM = 5;
const GLIDE_MS = 300;
// The server scales screen-size previews to this many pixels.
const DISPLAY_MAX_PIXELS = 4_000_000;
// Preview tickets last at least an hour.
const PREVIEW_MAX_AGE_MS = 50 * 60 * 1000;

const viewer = {
  collection: null,
  index: -1,
  item: null,
  slide: null,
  slides: new Map(), // by position on the track
  position: 0,
  scale: 1,
  x: 0,
  y: 0,
  slideshow: null,
  closing: false,
  token: 0,
  fillTimer: null,
  chromeTimer: null,
};

function viewerContext() {
  return (viewer.collection && viewer.collection.options.context) || {};
}

function openViewer(collection, index) {
  if (index < 0) return;
  if (viewer.closing) closeViewer();
  viewer.collection = collection;
  $("viewer").hidden = false;
  // Keys must not press the tile underneath.
  if (document.activeElement) document.activeElement.blur();
  $("viewer").style.setProperty("--dim", "1");
  document.body.classList.add("no-scroll");
  setThemeColor("#000000");
  // Going back in the browser closes the viewer instead of leaving the grid.
  if (!history.state || !history.state.viewer) history.pushState({ viewer: true }, "");
  showItem(index);
  const from = viewer.slide && tileFrame(viewer.slide);
  if (from) {
    viewer.slide.box.animate([from, { transform: "none", clipPath: "inset(0%)" }], { duration: motion(260), easing: "cubic-bezier(0.2, 0.8, 0.2, 1)" });
  }
  $("viewer").animate([{ backgroundColor: "rgba(0, 0, 0, 0)" }, {}], { duration: motion(200) });
}

// closeViewer removes everything at once; the library lock relies on that.
function closeViewer() {
  viewer.token++;
  viewer.closing = false;
  viewer.collection = null;
  if ($("viewer").hidden) return;
  stopSlideshow();
  exitTrim();
  clearSlides();
  viewer.item = null;
  $("viewer").hidden = true;
  $("viewer").classList.remove("chrome-hidden", "leaving");
  setThemeColor(null);
  if ($("sheet-backdrop").hidden) document.body.classList.remove("no-scroll");
}

// dismissViewer shrinks the photo back into its tile, then closes.
function dismissViewer() {
  if (viewer.closing) return;
  viewer.closing = true;
  stopSlideshow();
  const slide = viewer.slide;
  const token = ++viewer.token;
  if (history.state && history.state.viewer) history.back();
  if (!slide) return closeViewer();
  const tile = viewer.collection.tiles.get(slide.item.id);
  if (tile && !tileFrame(slide)) tile.scrollIntoView({ block: "center" });
  const current = zoomTransform();
  const to = tileFrame(slide) || { transform: current + " scale(0.9)", opacity: 0 };
  const duration = motion(220);
  $("viewer").classList.add("leaving");
  slide.box.animate([{ transform: current, clipPath: "inset(0%)" }, to], { duration, easing: "cubic-bezier(0.3, 0.7, 0.3, 1)", fill: "forwards" });
  $("viewer").animate([{}, { backgroundColor: "rgba(0, 0, 0, 0)" }], { duration, fill: "none" });
  setTimeout(() => {
    if (token === viewer.token) closeViewer();
  }, duration);
}

function motion(duration) {
  return window.matchMedia("(prefers-reduced-motion: reduce)").matches ? 0 : duration;
}

// tileFrame describes the slide's picture laid exactly over its grid tile, or
// null when that tile is not on screen.
function tileFrame(slide) {
  const tile = viewer.collection && viewer.collection.tiles.get(slide.item.id);
  if (!tile || !tile.isConnected || !slide.fitWidth) return null;
  const rect = tile.getBoundingClientRect();
  if (!rect.width || rect.bottom < 0 || rect.top > window.innerHeight) return null;
  const stage = $("viewer-stage").getBoundingClientRect();
  const scale = Math.max(rect.width / slide.fitWidth, rect.height / slide.fitHeight);
  const x = rect.left + rect.width / 2 - stage.left - stage.width / 2;
  const y = rect.top + rect.height / 2 - stage.top - stage.height / 2;
  const cropX = 50 * (1 - rect.width / (slide.fitWidth * scale));
  const cropY = 50 * (1 - rect.height / (slide.fitHeight * scale));
  return { transform: "translate(" + x + "px, " + y + "px) scale(" + scale + ")", clipPath: "inset(" + cropY + "% " + cropX + "%)" };
}

function setThemeColor(color) {
  for (const meta of document.querySelectorAll('meta[name="theme-color"]')) {
    if (!meta.dataset.color) meta.dataset.color = meta.content;
    meta.content = color || meta.dataset.color;
  }
}

// ---------------------------------------------------------------- slides

async function showItem(index, { removed = false } = {}) {
  const collection = viewer.collection;
  const initialToken = viewer.token;
  if (!collection || index < 0 || viewer.closing) return;
  if (index >= collection.items.length) {
    moveTrack(0, true);
    if (!collection.done) await collection.loadMore();
    if (index >= collection.items.length) return;
  }
  if (initialToken !== viewer.token || collection !== viewer.collection || $("viewer").hidden) return;
  viewer.token++;
  if (viewer.slide) leaveSlide(viewer.slide);
  const forward = index >= viewer.index;
  const item = collection.items[index];
  let slide = [...viewer.slides.values()].find((candidate) => candidate.item.id === item.id);
  const known = Boolean(slide);
  if (!slide) {
    clearSlides();
    viewer.position = 0;
    slide = addSlide(item, 0);
  }
  viewer.index = index;
  viewer.item = item;
  viewer.slide = slide;
  viewer.position = slide.position;
  moveTrack(0, known);
  renderViewerChrome(item);
  if (isVideo(item)) attachVideo(slide);
  else loadPhoto(slide);
  updateViewerNav();
  if (viewer.slideshow) scheduleSlide();
  clearTimeout(viewer.fillTimer);
  // A deleted photo stays on its slide until it has moved out of sight.
  if (removed) viewer.fillTimer = setTimeout(fillSlides, GLIDE_MS);
  else fillSlides();
  const ahead = collection.items[index + (forward ? 2 : -2)];
  if (ahead && ahead.display_url && !ahead.hidden && !ahead.trashed_at) new Image().src = ahead.display_url;
  if (index >= collection.items.length - 5 && !collection.done) {
    const token = viewer.token;
    collection.loadMore().then(() => {
      if (token !== viewer.token) return;
      fillSlides();
      updateViewerNav();
    });
  }
}

function updateViewerNav() {
  const collection = viewer.collection;
  $("viewer-prev").disabled = viewer.index === 0;
  $("viewer-next").disabled = collection.done && viewer.index >= collection.items.length - 1;
}

// fillSlides keeps exactly the neighbours of the current slide.
function fillSlides() {
  if (!viewer.slide || !viewer.collection) return;
  clearTimeout(viewer.fillTimer);
  const wanted = new Map();
  for (const offset of [-1, 0, 1]) {
    const item = viewer.collection.items[viewer.index + offset];
    if (item) wanted.set(viewer.position + offset, item);
  }
  for (const [position, slide] of [...viewer.slides]) {
    const item = wanted.get(position);
    if (!item || item.id !== slide.item.id) removeSlide(slide);
  }
  for (const [position, item] of wanted) {
    if (!viewer.slides.has(position)) addSlide(item, position);
  }
}

function addSlide(item, position) {
  const box = el("div", { class: "slide-box" });
  const root = el("div", { class: "slide" }, box);
  root.style.setProperty("left", "calc(" + position + " * (100% + " + SLIDE_GAP + "px))");
  const slide = { item, position, root, box, width: item.width || 4, height: item.height || 3, video: null, motion: null, loading: false, shown: "" };
  viewer.slides.set(position, slide);
  $("viewer-track").append(root);
  fitSlide(slide);
  const still = item.thumbnail_url || item.still;
  if (still) {
    const thumbnail = el("img", { class: "ready", alt: "", draggable: "false", src: still });
    thumbnail.addEventListener("load", () => measureSlide(slide, thumbnail.naturalWidth, thumbnail.naturalHeight));
    thumbnail.addEventListener("error", () => thumbnail.remove());
    box.append(thumbnail);
  }
  if (isVideo(item)) {
    root.append(el("button", { class: "slide-play", "aria-label": "Phát video", onclick: toggleVideo }, iconNode("play")));
  } else {
    loadPhoto(slide);
  }
  return slide;
}

function removeSlide(slide) {
  leaveSlide(slide);
  slide.root.remove();
  viewer.slides.delete(slide.position);
}

function clearSlides() {
  clearTimeout(viewer.fillTimer);
  for (const slide of [...viewer.slides.values()]) removeSlide(slide);
  viewer.slide = null;
}

// leaveSlide stops what only the slide on screen may do.
function leaveSlide(slide) {
  if (slide === viewer.slide) {
    stopLive();
    resetZoom();
  }
  if (slide.video) {
    releaseMedia(slide.video);
    slide.video.remove();
    slide.video = null;
    slide.root.classList.remove("playing", "loading");
  }
}

// fitSlide sizes the box to the picture, so zooming and panning know its edges.
function fitSlide(slide) {
  const stage = $("viewer-stage");
  const scale = Math.min(stage.clientWidth / slide.width, stage.clientHeight / slide.height);
  slide.fitWidth = slide.width * scale;
  slide.fitHeight = slide.height * scale;
  slide.box.style.setProperty("width", slide.fitWidth + "px");
  slide.box.style.setProperty("height", slide.fitHeight + "px");
}

// measureSlide corrects the shape when the listed size was missing or wrong.
function measureSlide(slide, width, height) {
  if (!width || !height || Math.abs(width / height / (slide.width / slide.height) - 1) < 0.02) return;
  slide.width = width;
  slide.height = height;
  fitSlide(slide);
}

async function loadPhoto(slide) {
  if (slide.loading || slide.shown) return;
  slide.loading = true;
  slide.root.classList.add("loading");
  const oldNote = slide.root.querySelector(".slide-note");
  if (oldNote) oldNote.remove();
  for (const source of ["display_url", "view_url"]) {
    // Neighbours wait for their turn before fetching a whole original.
    if (source === "view_url" && viewer.slide !== slide) break;
    if (slide.item[source] && (await showSource(slide, source))) break;
  }
  slide.loading = false;
  slide.root.classList.remove("loading");
  if (!slide.shown && viewer.slide === slide) {
    slide.root.append(el("p", { class: "slide-note", text: navigator.onLine
      ? "Không hiển thị được ảnh này. Bấm Chia sẻ để lưu về máy rồi mở bằng app Ảnh."
      : "Không có mạng. Thử lại sau." }));
  }
  sharpen(); // the photo may have been zoomed while it was loading
}

async function showSource(slide, source) {
  const image = el("img", { alt: slide.item.original_filename, draggable: "false" });
  try {
    await ensureFresh(slide.item, source === "display_url" ? PREVIEW_MAX_AGE_MS : TICKET_MAX_AGE_MS);
    image.src = slide.item[source];
    await image.decode();
  } catch {
    return false;
  }
  if (!slide.root.isConnected) return true;
  slide.shown = source;
  measureSlide(slide, image.naturalWidth, image.naturalHeight);
  slide.box.append(image);
  requestAnimationFrame(() => image.classList.add("ready"));
  return true;
}

// sharpen swaps in the original once zooming would show the preview's limits.
function sharpen() {
  const slide = viewer.slide;
  if (!slide || viewer.scale < 1.8 || slide.shown !== "display_url" || slide.loading) return;
  if (slide.width * slide.height <= DISPLAY_MAX_PIXELS && (slide.item.width || 0) * (slide.item.height || 0) <= DISPLAY_MAX_PIXELS) return;
  slide.loading = true;
  showSource(slide, "view_url").then(() => {
    slide.loading = false;
  });
}

function renderViewerChrome(item) {
  const taken = item.captured_at ? new Date(item.captured_at) : new Date(item.created_at);
  $("viewer-date").textContent = dayLabel(taken);
  $("viewer-place").textContent = [timeFormat.format(taken), item.place_name, item.mine ? "" : item.owner_name].filter(Boolean).join(" · ");
  $("viewer-live").hidden = !item.live_video;
  $("viewer-video").hidden = !isVideo(item);
  const caption = $("viewer-caption");
  caption.hidden = !item.caption;
  caption.textContent = item.caption || "";
  const album = viewerContext().album;
  const actions = [];
  if (item.trashed_at) {
    actions.push(actionButton("restore", "Khôi phục", () => viewerBatch("restore", item)));
    actions.push(actionButton("trash", "Xoá vĩnh viễn", () => viewerBatch("purge", item), { danger: true }));
  } else {
    actions.push(actionButton("share", "Chia sẻ", () => shareItems([item])));
    if (album && album.shared) {
      actions.push(actionButton(item.liked ? "heart-fill" : "heart", item.like_count ? String(item.like_count) : "Thích", () => toggleLike(item), { on: item.liked }));
      actions.push(actionButton("comment", item.comment_count ? String(item.comment_count) : "Bình luận", () => openComments(item)));
    } else if (item.mine) {
      actions.push(actionButton(item.favorite ? "heart-fill" : "heart", "Yêu thích", () => toggleFavorite(item), { on: item.favorite }));
    }
    actions.push(actionButton("info", "Thông tin", () => openInfo(item)));
    if (isVideo(item)) actions.push(actionButton("scissors", "Cắt", () => enterTrim(item)));
    if (item.mine) actions.push(actionButton("trash", "Xoá", () => viewerBatch("trash", item)));
  }
  $("viewer-actions").replaceChildren(...actions);
}

function viewerStep(delta) {
  const next = viewer.index + delta;
  if (!viewer.collection || next < 0 || (viewer.collection.done && next >= viewer.collection.items.length)) {
    moveTrack(0, true);
    return;
  }
  showItem(next);
}

// ---------------------------------------------------------------- slideshow

function nextSlide() {
  if (!viewer.slideshow) return;
  const collection = viewer.collection;
  if (viewer.index >= collection.items.length - 1 && collection.done) {
    stopSlideshow();
    toast("Hết trình chiếu");
    return;
  }
  viewerStep(1);
  scheduleSlide();
}

// Videos move on when they end, unless they cannot be played.
function scheduleSlide({ skipVideo = false } = {}) {
  clearTimeout(viewer.slideshow);
  viewer.slideshow = setTimeout(() => {
    if (skipVideo || !viewer.item || !isVideo(viewer.item)) nextSlide();
  }, 3500);
}

function startSlideshow() {
  viewer.slideshow = -1;
  $("viewer").classList.add("chrome-hidden");
  scheduleSlide();
  if (viewer.slide && viewer.slide.video) playVideo(viewer.slide);
  toast("Trình chiếu · chạm để dừng");
}

function stopSlideshow() {
  if (!viewer.slideshow) return;
  clearTimeout(viewer.slideshow);
  viewer.slideshow = null;
  $("viewer").classList.remove("chrome-hidden");
}

// ---------------------------------------------------------------- video

// playVideo starts a slide's video. When the browser wants a tap before it
// plays sound, a slideshow goes on muted, or skips the video.
async function playVideo(slide) {
  const { video } = slide;
  try {
    await video.play();
  } catch (error) {
    if (error.name === "AbortError" || !viewer.slideshow || slide.video !== video) return;
    video.muted = true;
    try {
      await video.play();
    } catch {
      if (viewer.slideshow && slide.video === video) scheduleSlide({ skipVideo: true });
    }
  }
}

function attachVideo(slide) {
  const video = el("video", { playsinline: true, preload: "metadata", "aria-label": slide.item.original_filename });
  slide.video = video;
  slide.box.append(video);
  const reveal = () => video.classList.add("ready");
  video.addEventListener("loadeddata", reveal);
  video.addEventListener("loadedmetadata", () => measureSlide(slide, video.videoWidth, video.videoHeight));
  video.addEventListener("waiting", () => slide.root.classList.add("loading"));
  video.addEventListener("playing", () => {
    reveal();
    slide.root.classList.remove("loading");
    hideChromeSoon();
  });
  for (const type of ["play", "pause", "ended", "timeupdate", "durationchange", "volumechange"]) {
    video.addEventListener(type, renderVideoBar);
  }
  video.addEventListener("ended", nextSlide);
  video.addEventListener("error", () => {
    if (slide.video !== video || !video.src) return;
    // A long video can outlive its ticket; carry on from the same place.
    if (Date.now() - slide.sourcedAt > TICKET_MAX_AGE_MS) sourceVideo(slide);
    else {
      slide.root.classList.remove("loading", "playing");
      if (viewer.slideshow) scheduleSlide({ skipVideo: true });
      toast("Không phát được video này. Bấm Chia sẻ để lưu về máy rồi mở bằng app Ảnh.");
    }
  });
  sourceVideo(slide);
  renderVideoBar();
}

async function sourceVideo(slide) {
  const { item, video } = slide;
  const at = video.ended ? 0 : video.currentTime;
  try {
    await ensureFresh(item);
  } catch (error) {
    handleError(error);
    if (slide.video !== video) return;
    video.pause();
    slide.root.classList.remove("playing", "loading");
    if (viewer.slideshow) scheduleSlide({ skipVideo: true });
    return;
  }
  if (slide.video !== video) return;
  const play = Boolean(viewer.slideshow) || slide.root.classList.contains("playing");
  slide.sourcedAt = item.ticketsAt;
  video.src = item.view_url + "#t=0.001"; // iOS draws no picture before playing without a start time
  if (at > 0) video.addEventListener("loadedmetadata", () => (video.currentTime = at), { once: true });
  if (play) playVideo(slide);
}

function toggleVideo() {
  const slide = viewer.slide;
  if (!slide || !slide.video) return;
  const { video } = slide;
  if (!video.paused && !video.error) return video.pause();
  if (!video.src || video.error || Date.now() - slide.sourcedAt > TICKET_MAX_AGE_MS) {
    slide.root.classList.add("playing");
    sourceVideo(slide);
  }
  // Called within the tap even without a source yet, so that Safari allows it.
  video.play().catch(() => {});
}

function renderVideoBar() {
  const slide = viewer.slide;
  const video = slide && slide.video;
  if (!video) return;
  const playing = !video.paused && !video.ended;
  slide.root.classList.toggle("playing", playing);
  if (!playing) slide.root.classList.remove("loading");
  if (!playing) $("viewer").classList.toggle("chrome-hidden", Boolean(viewer.slideshow));
  setIcon("video-play", playing ? "pause" : "play");
  $("video-play").setAttribute("aria-label", playing ? "Dừng" : "Phát");
  setIcon("video-mute", video.muted ? "mute" : "sound");
  $("video-mute").setAttribute("aria-label", video.muted ? "Bật tiếng" : "Tắt tiếng");
  const duration = video.duration || (slide.item.duration_ms || 0) / 1000;
  const seek = $("video-seek");
  if (!seek.matches(":active")) seek.value = String(duration ? Math.round((video.currentTime / duration) * 1000) : 0);
  seek.style.setProperty("--done", seek.value / 10 + "%");
  $("video-time").textContent = formatDuration(video.currentTime * 1000);
  $("video-length").textContent = formatDuration(duration * 1000);
}

function hideChromeSoon() {
  clearTimeout(viewer.chromeTimer);
  viewer.chromeTimer = setTimeout(() => {
    const slide = viewer.slide;
    if (slide && slide.root.classList.contains("playing") && !$("video-seek").matches(":active")) $("viewer").classList.add("chrome-hidden");
  }, 2000);
}

function enableVideoBar() {
  $("video-play").addEventListener("click", toggleVideo);
  $("video-mute").addEventListener("click", () => {
    const video = viewer.slide && viewer.slide.video;
    if (video) video.muted = !video.muted;
  });
  $("video-seek").addEventListener("input", (event) => {
    const video = viewer.slide && viewer.slide.video;
    if (!video || !video.duration) return;
    video.currentTime = (event.target.value / 1000) * video.duration;
    hideChromeSoon();
  });
}

// ---------------------------------------------------------------- live photos

// Live Photos play their motion while the LIVE badge is tapped or the photo
// is pressed and held, like Photos.
async function playLive() {
  const slide = viewer.slide;
  if (!slide || !slide.item.live_video || slide.motion) return;
  const item = slide.item;
  const video = el("video", { playsinline: true });
  slide.motion = video;
  slide.box.append(video);
  video.addEventListener("playing", () => video.classList.add("ready"));
  video.addEventListener("ended", stopLive);
  video.addEventListener("error", stopLive);
  try {
    // A video paired by its name has tickets of its own.
    await ensureFresh(item.pairedByName ? item.live_video : item);
  } catch (error) {
    stopLive();
    handleError(error);
    return;
  }
  if (slide.motion !== video) return;
  video.src = item.live_video.view_url;
  video.play().catch(() => {
    video.muted = true; // sound needs a tap that the browser still remembers
    return video.play();
  }).catch(() => {});
}

function stopLive() {
  const slide = viewer.slide;
  if (!slide || !slide.motion) return;
  const video = slide.motion;
  slide.motion = null;
  releaseMedia(video);
  video.remove();
}

// ---------------------------------------------------------------- viewer actions

// changeItem shows a change at once and takes it back if the server refuses.
async function changeItem(item, change, undo, request) {
  const collection = viewer.collection;
  const render = () => {
    if (collection) collection.refresh(item);
    if (viewer.item === item) renderViewerChrome(item);
  };
  change();
  render();
  try {
    await request();
  } catch (error) {
    undo();
    render();
    handleError(error);
  }
}

function toggleFavorite(item) {
  const favorite = !item.favorite;
  return changeItem(item, () => (item.favorite = favorite), () => (item.favorite = !favorite),
    () => apiJSON("/v1/assets/" + item.id, "PATCH", { favorite }));
}

function toggleLike(item) {
  const album = viewerContext().album;
  const liked = !item.liked;
  const set = (value) => {
    item.liked = value;
    item.like_count = Math.max(0, (item.like_count || 0) + (value ? 1 : -1));
  };
  return changeItem(item, () => set(liked), () => set(!liked),
    () => apiJSON("/v1/albums/" + album.id + "/likes", "POST", { asset_id: item.id, liked }));
}

// viewerRemove takes the item out of the grid and moves on to the next one,
// unless the person has already moved on or closed the viewer.
async function viewerRemove(item, request, message) {
  const { collection } = viewer;
  // The question or menu may have been open while the viewer moved on.
  if (!collection || viewer.item !== item) return;
  try {
    await request();
  } catch (error) {
    handleError(error);
    return;
  }
  collection.remove([item.id]);
  toast(message);
  if (viewer.collection !== collection || !viewer.item) return;
  if (viewer.item.id !== item.id) {
    const index = collection.items.findIndex((candidate) => candidate.id === viewer.item.id);
    if (index >= 0) viewer.index = index;
    fillSlides();
    updateViewerNav();
  } else if (collection.items.length) {
    showItem(Math.min(viewer.index, collection.items.length - 1), { removed: true });
  } else {
    closeViewer();
  }
}

async function viewerBatch(action, item) {
  const question = {
    trash: ["Xoá mục này?", "Mục này sẽ nằm trong \"Đã xoá gần đây\" " + trashDays() + " ngày.", "Xoá"],
    purge: ["Xoá vĩnh viễn mục này?", "Không thể hoàn tác.", "Xoá vĩnh viễn"],
  }[action];
  if (question && !(await askConfirm(...question))) return;
  await viewerRemove(item, () => apiJSON("/v1/assets/batch", "POST", { ids: withLiveVideos([item]), action }),
    { trash: "Đã chuyển vào Đã xoá gần đây", purge: "Đã xoá vĩnh viễn", restore: "Đã khôi phục", hide: "Đã ẩn", unhide: "Đã bỏ ẩn" }[action]);
}

function removeCurrentFromAlbum(album, item) {
  return viewerRemove(item, () => apiJSON("/v1/albums/" + album.id + "/assets/remove", "POST", { ids: withLiveVideos([item]) }), "Đã bỏ khỏi album");
}

function openViewerMenu() {
  const item = viewer.item;
  if (!item) return;
  const album = viewerContext().album;
  openSheet("Tuỳ chọn", menu([
    item.mine && !item.trashed_at ? { label: "Thêm vào album", icon: "plus", action: () => openAlbumPicker([item]) } : null,
    item.mine && !item.trashed_at ? { label: item.hidden ? "Bỏ ẩn" : "Ẩn", icon: item.hidden ? "eye" : "eye-off", action: () => viewerBatch(item.hidden ? "unhide" : "hide", item) } : null,
    album && album.is_owner ? { label: "Đặt làm ảnh bìa album", icon: "photo", action: () => setCover(album, item) } : null,
    album && (album.is_owner || item.mine) ? { label: "Bỏ khỏi album", icon: "minus", action: () => removeCurrentFromAlbum(album, item) } : null,
    { label: "Trình chiếu", icon: "play", action: () => startSlideshow() },
    ...(savesByShare([item]) ? [
      { label: "Lưu vào app Ảnh", icon: "download", action: () => prepareShare([item]) },
    ] : [
      { label: "Tải bản gốc", icon: "download", action: () => downloadOriginal(item) },
      item.live_video ? { label: "Tải video của Live Photo", icon: "live", action: () => downloadOriginal({ ...item.live_video }) } : null,
    ]),
    item.latitude !== undefined && item.latitude !== null ? { label: "Mở trong Bản đồ", icon: "pin", action: () => window.open(mapsLink(item.latitude, item.longitude, item.place_name), "_blank", "noopener") } : null,
  ]));
}

// ---------------------------------------------------------------- gestures

function moveTrack(drag = 0, glide = false) {
  const track = $("viewer-track");
  track.classList.toggle("glide", glide);
  track.style.setProperty("transform", "translateX(calc(" + -viewer.position + " * (100% + " + SLIDE_GAP + "px) + " + drag + "px))");
}

function zoomTransform() {
  return "translate(" + viewer.x + "px, " + viewer.y + "px) scale(" + viewer.scale + ")";
}

function applyZoom(glide = false) {
  const slide = viewer.slide;
  if (!slide) return;
  slide.box.classList.toggle("glide", glide);
  slide.box.style.setProperty("transform", zoomTransform());
}

function resetZoom(glide = false) {
  viewer.scale = 1;
  viewer.x = 0;
  viewer.y = 0;
  applyZoom(glide);
}

// panLimit is how far the zoomed picture may move before showing its edge.
function panLimit() {
  const stage = $("viewer-stage");
  return {
    x: Math.max(0, (viewer.slide.fitWidth * viewer.scale - stage.clientWidth) / 2),
    y: Math.max(0, (viewer.slide.fitHeight * viewer.scale - stage.clientHeight) / 2),
  };
}

function settleZoom() {
  if (!viewer.slide) return;
  if (viewer.scale <= 1.02) return resetZoom(true);
  viewer.scale = Math.min(MAX_ZOOM, viewer.scale);
  const limit = panLimit();
  viewer.x = Math.min(limit.x, Math.max(-limit.x, viewer.x));
  viewer.y = Math.min(limit.y, Math.max(-limit.y, viewer.y));
  applyZoom(true);
  sharpen();
}

// Past an edge the picture follows the finger more slowly.
function resist(value, limit) {
  const over = Math.abs(value) - limit;
  return over > 0 ? Math.sign(value) * (limit + over * 0.35) : value;
}

function enableViewerGestures() {
  const stage = $("viewer-stage");
  const pointers = new Map();
  let gesture = null;
  let lastTap = 0;
  let tapTimer = null;
  let holdTimer = null;

  // Coordinates from the centre of the stage, where the picture is centred.
  const fromCentre = (x, y) => {
    const rect = stage.getBoundingClientRect();
    return { x: x - rect.left - rect.width / 2, y: y - rect.top - rect.height / 2 };
  };
  // Zooms while keeping the picture under the given point in place.
  const zoomAt = (scale, point, start = { scale: viewer.scale, x: viewer.x, y: viewer.y, point }) => {
    viewer.scale = scale;
    viewer.x = point.x - ((start.point.x - start.x) * scale) / start.scale;
    viewer.y = point.y - ((start.point.y - start.y) * scale) / start.scale;
  };
  const pinchState = () => {
    const [a, b] = [...pointers.values()];
    return { distance: Math.max(1, Math.hypot(a.x - b.x, a.y - b.y)), point: fromCentre((a.x + b.x) / 2, (a.y + b.y) / 2) };
  };
  // keepOpen takes back the dimming of a pull that does not close the viewer.
  const keepOpen = () => {
    $("viewer").classList.remove("leaving");
    $("viewer").style.setProperty("--dim", "1");
  };
  const startAt = (kind, x, y) => ({ kind, x, y, dx: 0, dy: 0, vx: 0, vy: 0, time: performance.now(), started: performance.now(), panX: viewer.x, panY: viewer.y, base: 0 });
  const track = (event) => {
    const now = performance.now();
    const elapsed = Math.max(1, now - gesture.time);
    const dx = event.clientX - gesture.x;
    const dy = event.clientY - gesture.y;
    gesture.vx = 0.6 * ((dx - gesture.dx) / elapsed) + 0.4 * gesture.vx;
    gesture.vy = 0.6 * ((dy - gesture.dy) / elapsed) + 0.4 * gesture.vy;
    gesture.dx = dx;
    gesture.dy = dy;
    gesture.time = now;
  };

  stage.addEventListener("pointerdown", (event) => {
    if (!$("trimmer").hidden || !viewer.slide || viewer.closing) return;
    if (event.pointerType === "mouse" && event.button !== 0) return;
    // A finger lifted after the viewer had closed was never reported.
    if (event.isPrimary) pointers.clear();
    pointers.set(event.pointerId, { x: event.clientX, y: event.clientY });
    clearTimeout(holdTimer);
    if (pointers.size === 2) {
      // Two fingers always zoom, whatever the first one had begun.
      if (gesture && gesture.kind === "swipe") moveTrack(0, true);
      else if (gesture && gesture.kind === "dismiss") keepOpen();
      else if (gesture && gesture.kind === "hold") stopLive();
      gesture = { kind: "pinch", scale: viewer.scale, x: viewer.x, y: viewer.y, ...pinchState() };
      return;
    }
    if (pointers.size > 1) return;
    gesture = startAt("pending", event.clientX, event.clientY);
    gesture.button = Boolean(event.target.closest("button"));
    if (viewer.item.live_video && viewer.scale === 1) {
      holdTimer = setTimeout(() => {
        if (gesture && gesture.kind === "pending") {
          gesture.kind = "hold";
          playLive();
        }
      }, 350);
    }
  });

  stage.addEventListener("pointermove", (event) => {
    if (!pointers.has(event.pointerId) || !gesture || !viewer.slide) return;
    pointers.set(event.pointerId, { x: event.clientX, y: event.clientY });
    if (gesture.kind === "pinch") {
      if (pointers.size < 2) return;
      const now = pinchState();
      const scale = (gesture.scale * now.distance) / gesture.distance;
      zoomAt(scale < 1 ? 1 - (1 - scale) * 0.4 : Math.min(scale, MAX_ZOOM * 1.2), now.point, gesture);
      applyZoom();
      return;
    }
    track(event);
    const { dx, dy } = gesture;
    if (gesture.kind === "pending" && Math.hypot(dx, dy) > 8) {
      clearTimeout(holdTimer);
      stage.setPointerCapture(event.pointerId);
      if (viewer.scale > 1) gesture.kind = "pan";
      else if (Math.abs(dx) > Math.abs(dy)) {
        gesture.kind = "swipe";
        fillSlides();
        // Take over a slide that is still gliding from where it is.
        const shown = new DOMMatrixReadOnly(getComputedStyle($("viewer-track")).transform).m41;
        gesture.base = shown + viewer.position * (stage.clientWidth + SLIDE_GAP);
      } else gesture.kind = dy > 0 ? "dismiss" : "ignored";
    }
    if (gesture.kind === "pan") {
      const limit = panLimit();
      viewer.x = resist(gesture.panX + dx, limit.x);
      viewer.y = resist(gesture.panY + dy, limit.y);
      applyZoom();
    } else if (gesture.kind === "swipe") {
      const end = dx > 0 ? viewer.index === 0 : viewer.collection.done && viewer.index >= viewer.collection.items.length - 1;
      moveTrack(gesture.base + (end ? dx * 0.35 : dx));
    } else if (gesture.kind === "dismiss") {
      const pulled = Math.max(0, dy);
      viewer.x = dx;
      viewer.y = pulled;
      viewer.scale = Math.max(0.7, 1 - pulled / 1200);
      applyZoom();
      $("viewer").classList.add("leaving");
      $("viewer").style.setProperty("--dim", String(Math.max(0.2, 1 - pulled / 500)));
    }
  });

  const tap = (event) => {
    if (viewer.slideshow) return stopSlideshow();
    // Double tap zooms in on the spot; single tap shows or hides controls.
    if (performance.now() - lastTap < 280) {
      clearTimeout(tapTimer);
      lastTap = 0;
      if (viewer.scale > 1) return resetZoom(true);
      zoomAt(2.5, fromCentre(event.clientX, event.clientY));
      return settleZoom();
    }
    lastTap = performance.now();
    tapTimer = setTimeout(() => {
      $("viewer").classList.toggle("chrome-hidden");
      hideChromeSoon();
    }, 280);
  };

  const finish = (event) => {
    clearTimeout(holdTimer);
    if (!pointers.delete(event.pointerId) || !gesture) return;
    const ended = gesture;
    if (!viewer.slide || !viewer.collection) {
      gesture = null;
      return;
    }
    if (ended.kind === "pinch") {
      // The finger that stays down goes on moving the picture.
      const [left] = [...pointers.values()];
      gesture = left ? startAt(viewer.scale > 1 ? "pan" : "ignored", left.x, left.y) : null;
      if (!left || viewer.scale <= 1) settleZoom();
      return;
    }
    if (pointers.size) return;
    gesture = null;
    const cancelled = event.type === "pointercancel";
    if (ended.kind === "hold") stopLive();
    else if (ended.kind === "pan") {
      viewer.x += cancelled ? 0 : ended.vx * 160;
      viewer.y += cancelled ? 0 : ended.vy * 160;
      settleZoom();
    } else if (ended.kind === "swipe") {
      const reach = ended.dx + ended.vx * 180;
      const turn = !cancelled && Math.abs(reach) > stage.clientWidth * 0.35 && Math.sign(reach) === Math.sign(ended.dx);
      if (turn) viewerStep(ended.dx < 0 ? 1 : -1);
      else moveTrack(0, true);
    } else if (ended.kind === "dismiss") {
      if (!cancelled && (ended.dy > 110 || (ended.dy > 30 && ended.vy > 0.6))) return dismissViewer();
      keepOpen();
      resetZoom(true);
    } else if (ended.kind === "pending" && !cancelled && !ended.button && performance.now() - ended.started < 350) tap(event);
  };
  stage.addEventListener("pointerup", finish);
  stage.addEventListener("pointercancel", finish);
  stage.addEventListener("wheel", (event) => {
    if (!event.ctrlKey || !viewer.slide) return;
    event.preventDefault();
    zoomAt(Math.min(MAX_ZOOM, Math.max(1, viewer.scale * (event.deltaY < 0 ? 1.1 : 0.9))), fromCentre(event.clientX, event.clientY));
    settleZoom();
  }, { passive: false });

  window.addEventListener("resize", () => {
    if (!viewer.slide) return;
    for (const slide of viewer.slides.values()) fitSlide(slide);
    resetZoom();
    moveTrack();
  });
  window.addEventListener("popstate", (event) => {
    if ($("viewer").hidden || viewer.closing || (event.state && event.state.viewer)) return;
    closeSheet();
    closeViewer();
  });
  document.addEventListener("keydown", (event) => {
    if ($("viewer").hidden || !$("sheet-backdrop").hidden || !$("trimmer").hidden) {
      if (event.key === "Escape") closeSheet();
      return;
    }
    if (event.target.id === "video-seek") return;
    if (event.key === "ArrowRight") viewerStep(1);
    else if (event.key === "ArrowLeft") viewerStep(-1);
    else if (event.key === "Escape") dismissViewer();
  });
}
