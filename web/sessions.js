"use strict";

// 会话管理只加载绑定及事件元数据，业务正文保留在受限的恢复存储中。
function initSessionAdmin(root, api, showMsg, confirmDialog) {
  const $ = (selector) => root.querySelector(selector);
  const states = {
    active: "进行中", pending: "处理中", uncertain: "待恢复",
    needs_rebuild: "待重建", migrating: "迁移中", recovering: "恢复中",
    closed: "已结束", expired: "已到期", error: "待处理",
  };
  const eventNames = {
    created: "新建绑定", create: "新建绑定", continued: "继续对话", completed: "本轮完成",
    migrated: "账号迁移", migration: "账号迁移", rebuilt: "历史重建", rebuild: "历史重建",
    reset: "标记重建", needs_rebuild: "标记重建", closed: "结束会话", expired: "空闲到期",
    uncertain: "等待恢复", failed: "本轮未完成", cleanup: "清理记录",
  };
  let rows = [];
  let selectedId = null;

  function time(value) {
    if (!value || String(value).startsWith("0001-")) return "—";
    const date = new Date(value);
    return Number.isNaN(date.getTime()) ? "—" : date.toLocaleString("zh-CN", { hour12: false });
  }

  function stateBadge(state) {
    return `<span class="badge session-${esc(state)}">${esc(states[state] || state || "待处理")}</span>`;
  }

  function render() {
    const query = $("#session-search").value.trim().toLowerCase();
    const state = $("#session-state-filter").value;
    const filtered = rows.filter((row) => (state === "all" || row.state === state) && [row.scope, row.user_id, row.client_session_id, row.model, row.account_email, row.conversation_uuid].join(" ").toLowerCase().includes(query));
    $("#sessions-stats").textContent = `${rows.length} 条会话 · ${rows.filter((row) => ["active", "pending"].includes(row.state)).length} 条进行中`;
    $("#sessions-body").innerHTML = filtered.length ? filtered.map((row) => `<tr data-session-id="${row.id}">
      <td><strong class="session-value">${esc(row.user_id || "—")}</strong><small class="session-muted">${esc(row.scope || "—")}</small></td>
      <td><span class="mono session-identifier" title="${esc(row.client_session_id)}">${esc(row.client_session_id)}</span><small class="session-muted">迁移 ${Number(row.migration_count) || 0} 次</small></td>
      <td><span class="session-value">${esc(row.model || "—")}</span></td>
      <td><span class="session-value" title="${esc(row.account_email)}">${esc(row.account_email || (row.account_id ? `账号 #${row.account_id}` : "待分配"))}</span></td>
      <td>${stateBadge(row.state)}<small class="session-muted">版本 ${Number(row.generation) || 1}</small></td>
      <td class="session-time">${esc(time(row.last_used_at))}</td>
      <td class="session-actions"><button class="btn-sm" data-action="detail">详情</button><button class="btn-sm" data-action="reset" ${row.state === "pending" ? "disabled" : ""}>下轮重建</button><button class="btn-sm" data-action="close" ${["closed", "expired"].includes(row.state) ? "disabled" : ""}>结束</button></td>
    </tr>`).join("") : '<tr><td colspan="7" class="empty">暂无符合条件的会话</td></tr>';
  }

  async function load() {
    const button = $("#btn-sessions-refresh");
    button.disabled = true;
    try {
      const [data, settings] = await Promise.all([api("/api/sessions?limit=100"), api("/api/config")]);
      rows = data.sessions || [];
      $("#session-mode-status").textContent = settings.config?.session_enabled
        ? "会话绑定已启用。缺少可信用户或 session 标识的请求仍独立处理。"
        : "会话绑定暂未启用，可在「系统管理 → 持续会话」开启。";
      render();
      if (selectedId !== null) await detail(selectedId);
    } catch (error) {
      $("#sessions-body").innerHTML = `<tr><td colspan="7" class="empty">暂时无法读取会话：${esc(error.message)}</td></tr>`;
      showMsg("暂时无法读取会话，请稍后刷新", "err");
    } finally {
      button.disabled = false;
    }
  }

  async function detail(id) {
    try {
      const data = await api(`/api/sessions/${id}`);
      const row = data.session;
      selectedId = row.id;
      const values = [
        ["用户范围", `${row.scope} / ${row.user_id}`], ["客户端 session", row.client_session_id],
        ["绑定账号", row.account_email || `账号 #${row.account_id || "—"}`], ["网页会话", row.conversation_uuid || "待建立"],
        ["当前状态", states[row.state] || row.state], ["当前版本", row.generation],
        ["最近使用", time(row.last_used_at)], ["空闲清理时间", time(row.expires_at)],
        ["最近问题", row.last_error || "—"],
      ];
      $("#session-detail-meta").innerHTML = values.map(([key, value]) => `<div class="dl-row"><span class="dl-key">${esc(key)}</span><span class="dl-val mono">${esc(value)}</span></div>`).join("");
      $("#session-events").innerHTML = data.events?.length ? data.events.map((event) => `<article class="session-event">
        <div class="session-event-top"><strong>${esc(eventNames[event.kind] || event.kind)}</strong><time>${esc(time(event.created_at))}</time></div>
        <p>${esc(event.reason || "状态已更新")}</p>
        <small>版本 ${Number(event.generation) || 1}${event.from_account_id || event.to_account_id ? ` · 账号 ${Number(event.from_account_id) || "—"} → ${Number(event.to_account_id) || "—"}` : ""}</small>
      </article>`).join("") : '<p class="cfg-hint">暂无迁移或恢复事件</p>';
      $("#session-detail").classList.remove("hidden");
    } catch (error) {
      showMsg("暂时无法读取详情：" + error.message, "err");
    }
  }

  async function operate(id, action, button) {
    const rebuilding = action === "reset";
    const ok = await confirmDialog(rebuilding
      ? "下一轮请求将根据已保存历史建立新的网页会话；当前对话记录会保留。"
      : "结束这条会话绑定？历史会按保留策略清理，后续请求将重新建立网页会话。", {
      title: rebuilding ? "标记下轮重建" : "结束会话", okText: rebuilding ? "确认重建" : "确认结束",
    });
    if (!ok) return;
    button.disabled = true;
    try {
      await api(`/api/sessions/${id}/${action}`, "POST", {});
      showMsg(rebuilding ? "已标记，下轮请求将恢复历史" : "会话已结束", "ok");
      await load();
    } catch (error) {
      showMsg("暂时无法完成操作：" + error.message, "err");
    } finally {
      button.disabled = false;
    }
  }

  $("#btn-sessions-refresh").addEventListener("click", load);
  $("#session-search").addEventListener("input", render);
  $("#session-state-filter").addEventListener("change", render);
  $("#btn-session-detail-close").addEventListener("click", () => {
    selectedId = null;
    $("#session-detail").classList.add("hidden");
  });
  $("#sessions-body").addEventListener("click", (event) => {
    const button = event.target.closest("button[data-action]");
    const row = button?.closest("tr[data-session-id]");
    if (!row) return;
    if (button.dataset.action === "detail") detail(row.dataset.sessionId);
    else operate(row.dataset.sessionId, button.dataset.action, button);
  });
  return { load };
}
