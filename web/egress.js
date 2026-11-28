function initEgressAdmin(api, showMsg, confirmDialog, loadAccounts) {
  const element = (id) => document.getElementById(id);
  const dialog = element("egress-dialog");
  const form = element("egress-form");
  const status = element("egress-status");
  const formStatus = element("egress-form-status");
  const rows = element("egress-body");
  const name = element("egress-name");
  const url = element("egress-url");
  const select = element("egress-account-select");
  const save = element("egress-save");
  const checkedIPs = new Map();
  let proxies = [];
  let editing = null;
  let loading;

  function render() {
    rows.innerHTML = proxies.length ? proxies.map((proxy) => `<tr data-egress-id="${Number(proxy.id)}">
      <td>${esc(proxy.name)}</td>
      <td class="mono">${esc(proxy.address)}${proxy.has_auth ? ' <span class="cfg-hint">含凭据</span>' : ""}</td>
      <td>${Number(proxy.account_count)}</td>
      <td class="mono" data-egress-ip>${esc(checkedIPs.get(proxy.id) || "—")}</td>
      <td><button class="btn-sm" data-egress-action="check">检测</button> <button class="btn-sm" data-egress-action="edit">编辑</button> <button class="btn-sm btn-danger" data-egress-action="delete"${proxy.account_count ? ' disabled title="请先解除账号绑定"' : ""}>删除</button></td>
    </tr>`).join("") : '<tr><td colspan="5" class="empty">还没有添加出口</td></tr>';
  }

  async function load() {
    if (loading) return loading;
    loading = api("/api/egress").then((data) => {
      proxies = data.proxies || [];
      render();
    }).finally(() => { loading = null; });
    return loading;
  }

  function label(id) {
    if (!id) return "跟随全局";
    return proxies.find((proxy) => proxy.id === id)?.name || `出口 #${id}`;
  }

  function open(mode, value) {
    editing = { mode, value };
    const assigning = mode === "account";
    form.reset();
    formStatus.textContent = "";
    element("egress-dialog-title").textContent = assigning ? `设置出口 · ${value.email}` : value ? "编辑出口" : "添加出口";
    element("egress-edit-fields").classList.toggle("hidden", assigning);
    element("egress-account-field").classList.toggle("hidden", !assigning);
    name.required = !assigning;
    url.required = !assigning && !value;
    url.placeholder = value && !assigning ? "留空保留原地址和凭据" : "socks5://主机:端口";
    if (assigning) {
      select.replaceChildren(new Option("跟随全局", "0"), ...proxies.map((proxy) => new Option(`${proxy.name} · ${proxy.address}`, String(proxy.id))));
      select.value = String(value.egress_proxy_id || 0);
    } else {
      name.value = value?.name || "";
    }
    dialog.showModal();
    (assigning ? select : name).focus();
  }

  async function assign(account) {
    if (!account) return;
    try {
      await load();
      open("account", account);
    } catch (error) {
      showMsg(error.message, "err");
    }
  }

  element("egress-add").addEventListener("click", () => open("proxy", null));
  element("egress-refresh").addEventListener("click", () => load().catch((error) => { status.textContent = error.message; }));
  element("egress-close").addEventListener("click", () => dialog.close());
  dialog.addEventListener("close", () => { url.value = ""; });
  dialog.addEventListener("cancel", (event) => { if (save.disabled) event.preventDefault(); });
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (save.disabled) return;
    save.disabled = element("egress-close").disabled = true;
    formStatus.textContent = "正在保存…";
    try {
      const { mode, value } = editing;
      if (mode === "account") {
        await api("/api/accounts/egress", "PUT", { account_id: value.id, egress_proxy_id: Number(select.value) });
      } else {
        await api(value ? `/api/egress/${value.id}` : "/api/egress", value ? "PUT" : "POST", { name: name.value.trim(), url: url.value.trim() });
        if (value) checkedIPs.delete(value.id);
      }
      dialog.close();
      showMsg("出口设置已保存");
      if (mode === "account") await loadAccounts();
      else await load();
    } catch (error) {
      if (dialog.open) formStatus.textContent = error.message;
      else status.textContent = `已保存，请刷新列表：${error.message}`;
    } finally {
      save.disabled = element("egress-close").disabled = false;
    }
  });

  rows.addEventListener("click", async (event) => {
    const button = event.target.closest("button[data-egress-action]");
    if (!button) return;
    const row = button.closest("tr");
    const proxy = proxies.find((item) => item.id === Number(row.dataset.egressId));
    if (!proxy) return;
    const action = button.dataset.egressAction;
    if (action === "edit") return open("proxy", proxy);
    if (action === "delete" && !await confirmDialog(`删除出口「${proxy.name}」？`)) return;
    button.disabled = true;
    status.textContent = "";
    const ipCell = row.querySelector("[data-egress-ip]");
    if (action === "check") ipCell.textContent = "检测中…";
    try {
      if (action === "delete") {
        await api(`/api/egress/${proxy.id}`, "DELETE");
        checkedIPs.delete(proxy.id);
        await load();
      } else {
        const result = await api(`/api/egress/${proxy.id}/check`, "POST");
        if (proxies.includes(proxy)) checkedIPs.set(proxy.id, result.ip);
        ipCell.textContent = result.ip;
        status.textContent = `${proxy.name}：${result.ip}`;
      }
    } catch (error) {
      status.textContent = error.message;
      if (action === "check") ipCell.textContent = checkedIPs.get(proxy.id) || "—";
    } finally {
      button.disabled = false;
    }
  });
  return { load, assign, label };
}
