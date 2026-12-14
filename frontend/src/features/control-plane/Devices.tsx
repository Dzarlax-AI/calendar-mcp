import { useEffect, useState } from "react";
import { Copy, MonitorSmartphone } from "lucide-react";
import { addDevice, listDevices, revokeDevice, type NativeDevice } from "../../lib/api";
import "./devices.css";

export function Devices({ csrfToken }: { csrfToken: string }) {
  const [data, setData] = useState<Awaited<ReturnType<typeof listDevices>>>();
  const [name, setName] = useState("");
  const [token, setToken] = useState("");
  const [confirm, setConfirm] = useState<NativeDevice>();
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");

  useEffect(() => {
    let active = true;
    listDevices().then(result => { if (active) setData(result); })
      .catch(() => { if (active) setMessage("Unable to load devices. Reload Settings to try again."); });
    return () => { active = false; };
  }, []);

  useEffect(() => {
    if (!token) return;
    const dismiss = () => { setToken(""); setMessage(""); };
    const timer = window.setTimeout(dismiss, 60_000);
    window.addEventListener("pagehide", dismiss);
    return () => { window.clearTimeout(timer); window.removeEventListener("pagehide", dismiss); };
  }, [token]);

  async function create() {
    if (busy || token || !data || !name.trim()) return;
    setBusy(true); setMessage("");
    try {
      const result = await addDevice(csrfToken, name.trim());
      setData({ ...data, devices: [result.device, ...data.devices] });
      setToken(result.token); setName("");
    } catch {
      setMessage("Could not confirm creation. Reload Settings and revoke any unused device before retrying.");
    } finally { setBusy(false); }
  }

  async function revoke(device: NativeDevice) {
    if (busy || !data) return;
    setBusy(true); setMessage("");
    try {
      await revokeDevice(csrfToken, device.id);
      setData({ ...data, devices: data.devices.filter(d => d.id !== device.id) });
      setMessage("Device access revoked.");
    } catch { setMessage("Could not confirm revocation. Reload Settings to check access."); }
    finally { setBusy(false); setConfirm(undefined); }
  }

  async function copy(value: string, label: string) {
    try { await navigator.clipboard.writeText(value); setMessage(label + " copied."); }
    catch { setMessage("Select the value and copy it manually."); }
  }

  return <section className="surface-panel dayline-devices" aria-labelledby="device-title">
    <div className="panel-heading"><div><h2 id="device-title">Devices</h2>
      <p>Connect Dayline on iPhone, iPad or Mac. Use a separate app token for each device.</p></div>
      <MonitorSmartphone className="panel-icon" size={18}/></div>
    {!data && !message && <p role="status">Loading devices…</p>}
    {data && <>
      <div className="device-line"><label className="field">Server URL<input readOnly value={data.server}/></label>
        <button className="button button-outline" onClick={() => copy(data.server,"Server URL")}><Copy size={15}/> Copy URL</button></div>
      {token ? <>
        <div className="device-line"><label className="field">App token<input readOnly autoComplete="off" spellCheck={false} value={token}/></label>
          <button className="button button-primary" onClick={() => copy(token,"App token")}><Copy size={15}/> Copy token</button>
          <button className="button button-outline" onClick={() => {setToken(""); setMessage("");}}>Done</button></div>
        <p>Paste both values into Dayline. This token disappears in one minute and cannot be shown again.</p>
      </> : <form className="device-line" onSubmit={e => { e.preventDefault(); void create(); }}>
        <label className="field">Device name<input maxLength={60} required value={name} onChange={e => setName(e.target.value)} placeholder="My iPad"/></label>
        <button className="button button-primary" disabled={busy || !name.trim() || !!confirm}>Add device</button></form>}
      <p>Only devices added here are listed. Existing server tokens still work.</p>
      {data.devices.map(device => <div className="device-line device-entry" key={device.id}>
        <div><strong>{device.name}</strong><p>Added {new Date(device.created_ms).toLocaleString()}</p></div>
        {confirm?.id === device.id ? <>
          <p>Stop future access? Cached events may remain on this device.</p>
          <button className="button button-danger" disabled={busy} onClick={() => revoke(device)}>Confirm revoke</button>
          <button className="button button-outline" disabled={busy} onClick={() => setConfirm(undefined)}>Cancel</button>
        </> : <button className="button button-outline" disabled={busy || !!token || !!confirm} onClick={() => setConfirm(device)}>Revoke</button>}
      </div>)}
    </>}
    <div role="status">{message}</div>
  </section>;
}
