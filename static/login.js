'use strict';

const form = document.getElementById('login-form');
const username = document.getElementById('username');
const password = document.getElementById('password');
const errorBox = document.getElementById('login-error');
const submit = document.getElementById('login-submit');

function showError(message) {
  errorBox.textContent = message || '';
  errorBox.hidden = !message;
}

async function checkSession() {
  try {
    const response = await fetch('/api/session', {credentials:'same-origin'});
    if (response.ok) location.replace('/');
  } catch { /* offline; stay on login */ }
}

form.addEventListener('submit', async event => {
  event.preventDefault();
  showError('');
  const name = username.value.trim();
  if (!name || !password.value) {
    showError('请输入用户名和密码');
    return;
  }
  submit.disabled = true;
  submit.textContent = '正在登录…';
  try {
    const response = await fetch('/api/auth/login', {
      method: 'POST',
      credentials: 'same-origin',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({username: name, password: password.value})
    });
    let data = {};
    try { data = await response.json(); } catch { /* empty */ }
    if (!response.ok) {
      showError(data.error || '登录失败，请稍后再试');
      password.value = '';
      password.focus();
      return;
    }
    location.replace('/');
  } catch {
    showError('无法连接服务器，请检查服务是否仍在运行');
  } finally {
    submit.disabled = false;
    submit.textContent = '登录';
  }
});

checkSession();
