import { useEffect, useState } from "react";
import { effortsForModel, usable, type Choice, type HarnessInfo, type Session } from "../protocol/models";
import { useObserved } from "../store/observable";
import type { ServerConnection } from "../store/serverConnection";
import type { SessionStore } from "../store/sessionStore";
import { storage } from "../store/storage";
import { HarnessChoiceRow, custom, startingOptions } from "./NewSession";
import { Modal, Spinner } from "./primitives";

/** The subtitle's picker: the agent, model and effort. Permissions stay in
 *  the session menu. An empty model or effort is that agent's default.
 *  Changing the agent starts from the model and effort last used with it. */
export function ModelSwitch({
  connection,
  store,
  session,
  onClose,
}: {
  connection: ServerConnection;
  store: SessionStore;
  session: Session;
  onClose: () => void;
}) {
  useObserved(connection);
  const harnesses = connection.harnesses;
  const [harnessID, setHarnessID] = useState(session.harness);
  const [model, setModel] = useState("");
  const [customModel, setCustomModel] = useState("");
  const [effort, setEffort] = useState("");
  const [error, setError] = useState<string>();
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    if (!harnesses) void connection.refreshHarnesses();
  }, [connection, harnesses]);

  const harness = harnesses?.find((h) => h.id === harnessID);
  const chosen = chosenModel(harness, model, customModel);

  useEffect(() => {
    const h = connection.harnesses?.find((x) => x.id === harnessID);
    if (!h) return;
    const own = harnessID === session.harness;
    const o = startingOptions(
      h,
      own ? session.model : storage.get("lastModel." + h.id),
      own ? session.effort : storage.get("lastEffort." + h.id),
    );
    setModel(o.model);
    setCustomModel(o.customModel);
    setEffort(o.effort);
  }, [harnessID, connection.harnesses, session.harness, session.model, session.effort]);

  useEffect(() => {
    if (harness && effort && !effortsForModel(harness, chosen).some((e) => e.id === effort)) setEffort("");
  }, [chosen, harness, effort]);

  const apply = async () => {
    if (!harness || saving) return;
    setSaving(true);
    setError(undefined);
    const modelID = chosen ?? "";
    try {
      await store.setModel(harness.id, modelID, effort);
      storage.set("lastModel." + harness.id, modelID);
      storage.set("lastEffort." + harness.id, effort);
      onClose();
    } catch (e) {
      setError((e as Error).message);
      setSaving(false);
    }
  };

  const efforts = harness ? effortsForModel(harness, chosen) : [];
  return (
    <Modal
      title="Agent"
      onClose={onClose}
      trailing={
        saving ? (
          <Spinner />
        ) : (
          <button className="link strong" disabled={!harness || !usable(harness)} onClick={() => void apply()}>
            Change
          </button>
        )
      }
    >
      <div className="form">
        <h4 className="form-header">Agent</h4>
        <section className="form-section">
          {harnesses ? (
            <>
              {harnesses.map((h) => (
                <HarnessChoiceRow
                  key={h.id}
                  harness={h}
                  selected={h.id === harnessID}
                  limits={connection.limits.get(h.id)}
                  onSelect={() => setHarnessID(h.id)}
                />
              ))}
              {harnesses.length === 0 && <div className="form-row hint">No agents are installed on the server.</div>}
            </>
          ) : (
            <div className="form-row hint">
              <Spinner /> Checking installed agents…
            </div>
          )}
        </section>
        {harness && (
          <ModelEffort
            harness={harness}
            model={model}
            setModel={setModel}
            customModel={customModel}
            setCustomModel={setCustomModel}
            effort={effort}
            setEffort={setEffort}
            efforts={efforts}
          />
        )}
        {error && <div className="form-row small c-red">{error}</div>}
      </div>
    </Modal>
  );
}

function ModelEffort({
  harness,
  model,
  setModel,
  customModel,
  setCustomModel,
  effort,
  setEffort,
  efforts,
}: {
  harness: HarnessInfo;
  model: string;
  setModel: (m: string) => void;
  customModel: string;
  setCustomModel: (m: string) => void;
  effort: string;
  setEffort: (e: string) => void;
  efforts: Choice[];
}) {
  return (
    <>
      <h4 className="form-header">Options</h4>
      <section className="form-section">
        {!!harness.models?.length && (
          <label className="form-row">
            <span>Model</span>
            <select value={model} onChange={(e) => setModel(e.target.value)}>
              <option value="">Default</option>
              {harness.models.map((m) => (
                <option key={m.id} value={m.id}>
                  {m.name}
                </option>
              ))}
              {harness.caps.freeModel && <option value={custom}>Custom…</option>}
            </select>
          </label>
        )}
        {(model === custom || (harness.caps.freeModel && !harness.models?.length)) && (
          <label className="form-row">
            <span>Model id</span>
            <input className="text-field" value={customModel} onChange={(e) => setCustomModel(e.target.value)} autoCapitalize="off" autoCorrect="off" spellCheck={false} />
          </label>
        )}
        {efforts.length > 0 && (
          <label className="form-row">
            <span>Effort</span>
            <select value={effort} onChange={(e) => setEffort(e.target.value)}>
              <option value="">Default</option>
              {efforts.map((e) => (
                <option key={e.id} value={e.id}>
                  {e.name}
                </option>
              ))}
            </select>
          </label>
        )}
      </section>
    </>
  );
}

function chosenModel(harness: HarnessInfo | undefined, model: string, customModel: string): string | undefined {
  const id = model === custom || !harness?.models?.length ? customModel : model;
  return id || undefined;
}
