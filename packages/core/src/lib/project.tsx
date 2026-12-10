import { createContext, useCallback, useContext, useMemo, useState, type ReactNode } from "react";
import { useHotbedEnv } from "../api";
import { useSnapshot } from "./data";
import { scope } from "./projects";

type Choice = [project: string | null, choose: (project: string | null) => void];

const ProjectContext = createContext<Choice>([null, () => {}]);

export const PROJECT_STORAGE_KEY = "hotbed-project";

/**
 * The project the cockpit/app shows, null for every project. Kept via the
 * active HotbedEnvironment's storage adapter (localStorage on web, SecureStore
 * or AsyncStorage mirror on React Native).
 */
export function ProjectProvider({ children }: { children: ReactNode }) {
  const { storage } = useHotbedEnv();
  const [project, setProject] = useState<string | null>(() => {
    try {
      return storage.getItem(PROJECT_STORAGE_KEY);
    } catch {
      return null;
    }
  });
  const choose = useCallback(
    (p: string | null) => {
      setProject(p);
      try {
        if (p === null) storage.removeItem(PROJECT_STORAGE_KEY);
        else storage.setItem(PROJECT_STORAGE_KEY, p);
      } catch {
        // Storage unavailable; choice holds for this visit.
      }
    },
    [storage],
  );
  const value = useMemo<Choice>(() => [project, choose], [project, choose]);
  return <ProjectContext.Provider value={value}>{children}</ProjectContext.Provider>;
}

/** The project shown (null: every project, or one that is gone), and how to show another. */
export function useProject(enabled = true): Choice {
  const [project, choose] = useContext(ProjectContext);
  const { data } = useSnapshot(enabled);
  const known = project !== null && (data === undefined || (data.projects?.some((p) => p.name === project) ?? false));
  return [known ? project : null, choose];
}

/** The snapshot as the project shown sees it. */
export function useScopedSnapshot(enabled = true) {
  const q = useSnapshot(enabled);
  const [project] = useProject(enabled);
  const data = useMemo(() => (q.data ? scope(q.data, project) : undefined), [q.data, project]);
  return { ...q, data };
}
