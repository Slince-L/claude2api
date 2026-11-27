"use strict";

// 会话管理只加载绑定及事件元数据，业务正文保留在受限的恢复存储中。
function initSessionAdmin(root, api, showMsg, confirmDialog) {
  const $ = (selector) => root.querySelector(selector);
  const states = {
    active: "进行中", pending: "处理中", uncertain: "待恢复",
    needs_rebuild: "待核对", migrating: "迁移中", recovering: "恢复中",
    closed: "已结束", expired: "已到期", error: "待处理",
  };
  const eventNames = {
    created: "新建绑定", create: "新建绑定", continued: "继续对话", completed: "本轮完成",
    new_session: "新建绑定", branch_created: "创建消息分支", configuration_updated: "更新本轮配置",
    chat_recovered: "恢复原网页会话", chat_recreated: "重新建立网页会话", account_migrated: "切换网页账号",
    account_rate_limited: "账号暂时限流", account_unavailable: "账号已不可用", request_failed: "本轮未完成",
    candidate_discarded: "放弃候选绑定",
    migrated: "账号迁移", migration: "账号迁移", rebuilt: "历史重建", rebuild: "历史重建",
    reset: "标记核对原会话", needs_rebuild: "等待核对原会话", closed: "结束会话", expired: "空闲到期",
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

  function keyScoped(row) {
    return row.scope === "api-key" && /^key:\d+$/.test(String(row.user_id));
  }

  function identityLabel(row) {
    return keyScoped(row) ? `接入Key #${String(row.user_id).slice(4)}` : row.user_id || "—";
  }

  function render() {
    const query = $("#session-search").value.trim().toLowerCase();
    const state = $("#session-state-filter").value;
    const filtered = rows.filter((row) => (state === "all" || row.state === state) && [row.scope, row.user_id, row.client_session_id, row.model, row.account_email, row.conversation_uuid].join(" ").toLowerCase().includes(query));
    $("#sessions-stats").textContent = `${rows.length} 条会话 · ${rows.filter((row) => ["active", "pending"].includes(row.state)).length} 条进行中`;
    $("#sessions-body").innerHTML = filtered.length ? filtered.map((row) => `<tr data-session-id="${row.id}">
      <td><strong class="session-value" title="${esc(keyScoped(row) ? "按接入Key隔离，无法识别该Key后的真实ikun用户" : "可信网关提供的用户标识")}">${esc(identityLabel(row))}</strong><small class="session-muted">${esc(row.scope || "—")}</small></td>
      <td><span class="mono session-identifier" title="${esc(row.client_session_id)}">${esc(row.client_session_id)}</span><small class="session-muted">迁移 ${Number(row.migration_count) || 0} 次</small></td>
      <td><span class="session-value">${esc(row.model || "—")}</span></td>
      <td><span class="session-value" title="${esc(row.account_email)}">${esc(row.account_email || (row.account_id ? `账号 #${row.account_id}` : "待分配"))}</span><small class="session-muted session-identifier" title="${esc(row.conversation_uuid || "待建立")}">chat ${esc(row.conversation_uuid || "待建立")}</small></td>
      <td>${stateBadge(row.state)}<small class="session-muted" title="更换网页chat时递增，同一chat内新增消息分支不增加绑定代数">绑定代数 ${Number(row.generation) || 1}</small></td>
      <td class="session-time">${esc(time(row.last_used_at))}</td>
      <td class="session-actions"><button class="btn-sm" data-action="detail">详情</button><button class="btn-sm" data-action="reset" ${["pending", "closed", "expired"].includes(row.state) ? "disabled" : ""}>核对原会话</button><button class="btn-sm" data-action="close" ${["closed", "expired"].includes(row.state) ? "disabled" : ""}>结束</button></td>
    </tr>`).join("") : '<tr><td colspan="7" class="empty">暂无符合条件的会话</td></tr>';
  }

  async function load() {
    const button = $("#btn-sessions-refresh");
    button.disabled = true;
    try {
      const [data, settings] = await Promise.all([api("/api/sessions?limit=100"), api("/api/config")]);
      rows = data.sessions || [];
      $("#session-mode-status").textContent = settings.config?.session_enabled
        ? "会话绑定已启用。有可信用户标识时按用户隔离，否则按接入Key隔离；缺少 session 标识时独立处理。按Key绑定无法区分其后的真实ikun用户。"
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
        ["用户范围", `${row.scope} / ${identityLabel(row)}`], ["客户端 session", row.client_session_id],
        ["绑定账号", row.account_email || `账号 #${row.account_id || "—"}`], ["网页会话", row.conversation_uuid || "待建立"],
        ["当前状态", states[row.state] || row.state], ["绑定代数", row.generation],
        ["续聊检查点", `${Number(row.checkpoint_count) || 0} 个（当前绑定）`],
        ["最近使用", time(row.last_used_at)], ["空闲清理时间", time(row.expires_at)],
        ["最近问题", row.last_error || "—"],
      ];
      if (keyScoped(row)) values.splice(1, 0, ["身份说明", "按接入Key隔离，无法识别该Key后的真实ikun用户"]);
      $("#session-detail-meta").innerHTML = values.map(([key, value]) => `<div class="dl-row"><span class="dl-key">${esc(key)}</span><span class="dl-val mono">${esc(value)}</span></div>`).join("");
      $("#session-events").innerHTML = data.events?.length ? data.events.map((event) => `<article class="session-event">
        <div class="session-event-top"><strong>${esc(eventNames[event.kind] || event.kind)}</strong><time>${esc(time(event.created_at))}</time></div>
        <p>${esc(event.reason || "状态已更新")}</p>
        <small>绑定代数 ${Number(event.generation) || 1}${event.from_account_id || event.to_account_id ? ` · 账号 ${Number(event.from_account_id) || "—"} → ${Number(event.to_account_id) || "—"}` : ""}</small>
      </article>`).join("") : '<p class="cfg-hint">暂无迁移或恢复事件</p>';
      $("#session-detail").classList.remove("hidden");
    } catch (error) {
      showMsg("暂时无法读取详情：" + error.message, "err");
    }
  }

  async function operate(id, action, button) {
    const checking = action === "reset";
    const ok = await confirmDialog(checking
      ? "下一轮请求将核对并恢复原网页会话，保留当前账号和chat。此操作不会主动新建chat。"
      : "结束这条会话绑定？历史会按保留策略清理，后续使用请在客户端新建会话，当前session将不再继续。", {
      title: checking ? "核对原会话" : "结束会话", okText: checking ? "确认核对" : "确认结束",
    });
    if (!ok) return;
    button.disabled = true;
    try {
      await api(`/api/sessions/${id}/${action}`, "POST", {});
      showMsg(checking ? "已标记，下轮请求将核对原会话" : "会话已结束，请在客户端新建会话", "ok");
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
