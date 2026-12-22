import { create } from "zustand";

interface BrowserState {
  open: boolean;
  /** URL requested when the panel opens; empty keeps the current page. */
  url: string;
  /** Increments on every openWith() so the panel can react to re-requests. */
  nonce: number;
  openWith: (url?: string) => void;
  close: () => void;
}

/** Global visibility of the built-in browser panel (web/NAS builds). */
export const useBrowserStore = create<BrowserState>((set) => ({
  open: false,
  url: "",
  nonce: 0,
  openWith: (url) =>
    set((state) => ({
      open: true,
      url: url ?? "",
      nonce: state.nonce + 1,
    })),
  close: () => set({ open: false }),
}));
