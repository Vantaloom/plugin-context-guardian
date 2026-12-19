import * as React from "react"
import { Button, Input, SettingsCard, SettingsRow, SettingsRowLabel, toast } from "@vantaloom/ui"
import { SETTINGS_DIALOG_IDS, settingsPagesList } from "@vantaloom/plugin-sdk"

function ContextGuardianSettingsPage({ ctx }) {
  const [status, setStatus] = React.useState(null)
  const [settings, setSettings] = React.useState(null)
  const [saving, setSaving] = React.useState(false)

  const endpoint = React.useMemo(
    () => (ctx.backend?.getConnectionSnapshot?.()?.endpoint || window.location.origin).replace(/\/+$/, ""),
    [ctx]
  )

  const refresh = React.useCallback(async () => {
    try {
      const [statusRes, settingsRes] = await Promise.all([
        fetch(`${endpoint}/official.context-guardian/api/status`, { credentials: "include" }),
        fetch(`${endpoint}/official.context-guardian/api/settings`, { credentials: "include" }),
      ])
      for (const response of [statusRes, settingsRes]) {
        if (!response.ok) throw new Error(`HTTP ${response.status}`)
      }
      const [nextStatus, nextSettings] = await Promise.all([statusRes.json(), settingsRes.json()])
      setStatus(nextStatus)
      setSettings(nextSettings)
    } catch (error) {
      setStatus(null)
      setSettings(null)
      toast.error(`读取上下文守护设置失败：${error.message}`)
    }
  }, [endpoint])

  React.useEffect(() => {
    void refresh()
  }, [refresh])

  const update = async (patch) => {
    if (!settings) return
    setSaving(true)
    try {
      const res = await fetch(`${endpoint}/official.context-guardian/api/settings`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        credentials: "include",
        body: JSON.stringify({ ...(settings || {}), ...patch }),
      })
      if (!res.ok) {
        throw new Error((await res.text()).trim() || `HTTP ${res.status}`)
      }
      setSettings(await res.json())
      toast.success("上下文守护设置已保存")
    } catch (error) {
      toast.error(`保存失败：${error.message}`)
      await refresh()
    } finally {
      setSaving(false)
    }
  }

  const numberValue = (v) => String(v ?? "")
  const parse = (v) => {
    const n = Number(v)
    return Number.isFinite(n) ? Math.max(0, Math.min(100, Math.round(n))) : 0
  }

  return React.createElement(
    "div",
    { className: "flex flex-col gap-5" },
    React.createElement(
      SettingsCard,
      {
        title: "运行状态",
        action: React.createElement(Button, { type: "button", size: "sm", variant: "outline", onClick: () => void refresh() }, "刷新"),
      },
      React.createElement(
        SettingsRow,
        { className: "min-h-11 py-2" },
        React.createElement(SettingsRowLabel, null, "守护对象"),
        React.createElement("span", { className: "text-label text-muted-foreground" }, "Vantaloom 原生 VM 与 pi")
      ),
      React.createElement(
        SettingsRow,
        { className: "min-h-11 py-2" },
        React.createElement(SettingsRowLabel, null, "JEV 重读判定"),
        React.createElement(
          "span",
          { className: status?.jevPhase === "active" ? "text-label text-success-ink" : "text-label text-muted-foreground" },
          status?.jevPhase === "active" ? "已就绪" : `未就绪（${status?.jevReason || status?.jevPhase || "未知"}）`
        )
      )
    ),
    React.createElement(
      SettingsCard,
      { title: "压缩策略" },
      React.createElement(
        SettingsRow,
        { className: "min-h-11 py-2" },
        React.createElement(SettingsRowLabel, null, "提醒阈值（已用百分比）"),
        React.createElement(Input, {
          value: numberValue(settings?.softPercent),
          type: "number",
          min: 1,
          max: 100,
          className: "h-8 w-24",
          onChange: (e) => setSettings((cur) => ({ ...cur, softPercent: parse(e.target.value) })),
          onBlur: () => void update({}),
          disabled: saving || !settings,
        })
      ),
      React.createElement(
        SettingsRow,
        { className: "min-h-11 py-2" },
        React.createElement(SettingsRowLabel, null, "自动压缩阈值（已用百分比）"),
        React.createElement(Input, {
          value: numberValue(settings?.hardPercent),
          type: "number",
          min: 1,
          max: 100,
          className: "h-8 w-24",
          onChange: (e) => setSettings((cur) => ({ ...cur, hardPercent: parse(e.target.value) })),
          onBlur: () => void update({}),
          disabled: saving || !settings,
        })
      ),
      React.createElement(
        SettingsRow,
        { className: "min-h-11 py-2" },
        React.createElement(SettingsRowLabel, null, "启用守护"),
        React.createElement(
          Button,
          {
            type: "button",
            size: "sm",
            variant: settings?.disabled ? "outline" : "secondary",
            disabled: saving || !settings,
            onClick: () => void update({ disabled: !settings?.disabled }),
          },
          settings?.disabled ? "已停用" : "已启用"
        )
      )
    )
  )
}

export default {
  id: "market:official.context-guardian",
  apply(ctx) {
    ctx.ui.contribute(settingsPagesList(SETTINGS_DIALOG_IDS.extensions), {
      id: "market-plugin:official.context-guardian",
      group: "extensions",
      order: 42,
      label: "上下文守护",
      description: "真实用量提醒、自动压缩与 JEV 压缩后重读",
      mode: "scroll",
      render: () => React.createElement(ContextGuardianSettingsPage, { ctx }),
    })
  },
}
