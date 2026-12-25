(function () {
  "use strict";

  var selector = "[data-upstream-quota-refresh]";
  var form = document.querySelector(selector);
  if (!form) return;
  function pageAddress() {
    var url = new URL(window.location.href);
    ["msg", "quota_msg", "resource_msg", "relay_msg", "relay_error"].forEach(function (key) { url.searchParams.delete(key); });
    url.hash = "";
    return url.href;
  }
  var pageURL = pageAddress();
  var notice = document.querySelector("[data-relay-notice]");
  if (notice) window.setTimeout(function () { notice.hidden = true; }, 4000);
  var timer;
  var messageTimer;
  var polling = false;
  var status = document.querySelector("[data-upstream-quota-refresh-status]");

  function current() {
    return document.contains(form) && pageAddress() === pageURL;
  }

  function message(text, kind) {
    window.clearTimeout(messageTimer);
    status.textContent = text;
    status.hidden = !text;
    status.className = "alert" + (kind ? " " + kind : "");
    if (text && kind === "success") {
      messageTimer = window.setTimeout(function () {
        status.hidden = true;
        status.textContent = "";
      }, 4000);
    }
  }

  function scheduleButton() {
    window.clearTimeout(timer);
    var remaining = Number(form.getAttribute("data-refresh-next")) - Date.now();
    if (remaining > 0) {
      timer = window.setTimeout(scheduleButton, remaining);
    } else if (current() && !polling) {
      var button = form.querySelector("button");
      button.disabled = false;
      button.textContent = "刷新额度";
    }
  }

  function poll(attempt, failures) {
    if (!current()) { polling = false; return; }
    fetch(pageURL, { credentials: "same-origin", cache: "no-store", headers: { "Accept": "text/html" } })
      .then(function (response) {
        if (!response.ok) throw new Error("HTTP " + response.status);
        return response.text();
      }).then(function (html) {
        if (!current()) { polling = false; return; }
        var page = new DOMParser().parseFromString(html, "text/html");
        var next = page.querySelector(selector);
        if (!next) throw new Error("refresh form missing");
        var regions = Array.prototype.slice.call(page.querySelectorAll("[data-upstream-quota-region]"));
        document.querySelectorAll("[data-upstream-quota-region]").forEach(function (region) {
          var replacement = regions.find(function (candidate) {
            return candidate.getAttribute("data-upstream-quota-region") === region.getAttribute("data-upstream-quota-region");
          });
          if (replacement) region.replaceWith(document.importNode(replacement, true));
        });
        var replacement = document.importNode(next, true);
        form.replaceWith(replacement);
        form = replacement;
        var nextStatus = page.querySelector("[data-upstream-quota-refresh-status]");
        message(nextStatus ? nextStatus.textContent : "", nextStatus && nextStatus.getAttribute("data-refresh-kind"));
        if (form.getAttribute("data-refresh-running") === "true") {
          if (attempt >= 180) throw new Error("refresh timed out");
          timer = window.setTimeout(function () { poll(attempt + 1, 0); }, 1000);
        } else {
          polling = false;
          scheduleButton();
        }
      }).catch(function () {
        if (!current()) { polling = false; return; }
        if (attempt < 180 && failures < 4) {
          timer = window.setTimeout(function () { poll(attempt + 1, failures + 1); }, 1500);
          return;
        }
        polling = false;
        message("无法读取刷新结果，请稍后重试", "danger");
        var button = form.querySelector("button");
        button.disabled = false;
        button.textContent = "刷新额度";
      });
  }

  document.addEventListener("submit", function (event) {
    if (event.target !== form) return;
    event.preventDefault();
    var button = form.querySelector("button");
    if (polling || button.disabled) return;
    window.clearTimeout(timer);
    polling = true;
    button.disabled = true;
    button.textContent = "正在刷新…";
    message("正在从上游读取额度，完成后会自动更新");
    fetch(form.action, {
      method: "POST", body: new URLSearchParams(new FormData(form)), credentials: "same-origin",
      headers: { "Accept": "application/json", "Content-Type": "application/x-www-form-urlencoded;charset=UTF-8" }
    }).then(function (response) {
      if (!response.ok) throw new Error("HTTP " + response.status);
      return response.json();
    }).then(function (result) {
      if (!current()) { polling = false; return; }
      message(result.message);
      poll(0, 0);
    }).catch(function () {
      if (!current()) { polling = false; return; }
      polling = false;
      button.disabled = false;
      button.textContent = "刷新额度";
      message("额度刷新请求失败，请重试", "danger");
    });
  });

  message(status.textContent, status.getAttribute("data-refresh-kind"));
  if (form.getAttribute("data-refresh-running") === "true") {
    polling = true;
    poll(0, 0);
  } else {
    scheduleButton();
  }
})();
