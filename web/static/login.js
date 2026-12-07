"use strict";

const toggle = document.querySelector(".password-toggle");
const field = document.getElementById("mint-pass");
if (toggle && field) {
  toggle.hidden = false;
  toggle.addEventListener("click", () => {
    const reveal = field.type === "password";
    field.type = reveal ? "text" : "password";
    toggle.setAttribute("aria-pressed", String(reveal));
  });
}

const form = document.querySelector(".login-form");
const submit = form?.querySelector(".login-submit");
if (form && submit) {
  form.addEventListener("submit", () => {
    submit.textContent = "正在登录…";
    submit.disabled = true;
    form.setAttribute("aria-busy", "true");
  });
  window.addEventListener("pageshow", () => {
    submit.textContent = "登录";
    submit.disabled = false;
    form.removeAttribute("aria-busy");
  });
}
