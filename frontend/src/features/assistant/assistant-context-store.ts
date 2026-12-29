import { create } from "zustand";

export const ASSISTANT_DOCKED_STORAGE_KEY = "yearning-assistant-docked";

function readInitialDocked(): boolean {
  if (typeof window === "undefined") {
    return false;
  }
  try {
    return window.localStorage.getItem(ASSISTANT_DOCKED_STORAGE_KEY) === "1";
  } catch {
    return false;
  }
}

function persistDocked(docked: boolean): void {
  if (typeof window === "undefined") {
    return;
  }
  try {
    window.localStorage.setItem(ASSISTANT_DOCKED_STORAGE_KEY, docked ? "1" : "0");
  } catch {
    // Ignore storage quota or privacy-mode errors.
  }
}

interface AssistantWorkspaceContextState {
  activeDatasourceId: string;
  activeSchemaName: string;
  docked: boolean;
  setContext: (datasourceId: string, schemaName: string) => void;
  clearContext: () => void;
  setDocked: (docked: boolean) => void;
  toggleDocked: () => void;
}

export const useAssistantContextStore = create<AssistantWorkspaceContextState>((set) => ({
  activeDatasourceId: "",
  activeSchemaName: "",
  docked: readInitialDocked(),
  setContext: (activeDatasourceId, activeSchemaName) => {
    set({ activeDatasourceId, activeSchemaName });
  },
  clearContext: () => {
    set({ activeDatasourceId: "", activeSchemaName: "" });
  },
  setDocked: (docked) => {
    persistDocked(docked);
    set({ docked });
  },
  toggleDocked: () => {
    set((state) => {
      const next = !state.docked;
      persistDocked(next);
      return { docked: next };
    });
  },
}));
