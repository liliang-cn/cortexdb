import { lazy, Suspense, type ReactNode } from "react";
import { Loader2 } from "lucide-react";
import { BrowserRouter, Navigate, Route, Routes, useLocation } from "react-router";
import { routerBasename } from "@/api";
import { AppShell } from "@/components/shell/AppShell";
import { ActivityPage } from "@/pages/ActivityPage";
import { ChangesPage } from "@/pages/ChangesPage";
import { EntityPage } from "@/pages/EntityPage";
import { GraphPage } from "@/pages/GraphPage";
import { NotFoundPage } from "@/pages/NotFoundPage";
import { useText } from "@/lib/i18n";
import { routeShown } from "@/lib/pages";
import { legacyLibrarySearch } from "@/lib/graphViews";
import { legacyVersionsSearch } from "@/lib/ontologyTabs";
import { SHELL_TEXT } from "@/lib/shellStrings";

// The recalls, ontology (with its versions tab), analysis and stats pages are each a few hundred lines that
// most visits never open, so they load when they are first visited rather
// than with every page. (The graph page lazy-loads its two views' scenes, the
// graph and the library, and three with them.)
const RecallsPage = lazy(() => import("@/pages/RecallsPage").then((m) => ({ default: m.RecallsPage })));
const WorkflowsPage = lazy(() => import("@/pages/WorkflowsPage").then((m) => ({ default: m.WorkflowsPage })));
const OntologyPage = lazy(() => import("@/pages/OntologyPage").then((m) => ({ default: m.OntologyPage })));

const AnalysisPage = lazy(() => import("@/pages/AnalysisPage").then((m) => ({ default: m.AnalysisPage })));
const StatsPage = lazy(() => import("@/pages/StatsPage").then((m) => ({ default: m.StatsPage })));

function Loading({ children }: { children: ReactNode }) {
  const t = useText(SHELL_TEXT);
  return (
    <Suspense
      fallback={
        <div className="flex h-full min-h-40 items-center justify-center gap-2 text-sm text-muted-foreground">
          <Loader2 className="size-4 animate-spin" />
          {t.loading}
        </div>
      }
    >
      {children}
    </Suspense>
  );
}

/** /library was the library page; it is the graph page's library view now. */
function ToLibraryView() {
  const { search, hash } = useLocation();
  return <Navigate replace to={{ pathname: "/", search: legacyLibrarySearch(search), hash }} />;
}

/** /ontology-history was the versions page; it is the ontology page's versions tab now. */
function ToVersionsTab() {
  const { search, hash } = useLocation();
  return <Navigate replace to={{ pathname: "/ontology", search: legacyVersionsSearch(search), hash }} />;
}

export function App() {
  // The page may be mounted under a prefix of another mux; the server writes it
  // into <base href>, and the router follows it. A page the host left out has
  // no route, so a link that still reaches it lands on the not-found page.
  const shown = (path: string) => routeShown(path);
  return (
    <BrowserRouter basename={routerBasename()}>
      <Routes>
        <Route element={<AppShell />}>
          <Route index element={<GraphPage />} />
          {shown("/changes") && <Route path="changes" element={<ChangesPage />} />}
          <Route path="entity" element={<EntityPage />} />
          {shown("/activity") && <Route path="activity" element={<ActivityPage />} />}
          {shown("/recalls") && <Route path="recalls" element={<Loading><RecallsPage /></Loading>} />}
          {shown("/workflows") && <Route path="workflows" element={<Loading><WorkflowsPage /></Loading>} />}
          {shown("/library") && <Route path="library" element={<ToLibraryView />} />}
          {shown("/ontology") && <Route path="ontology" element={<Loading><OntologyPage /></Loading>} />}
          {shown("/ontology-history") && <Route path="ontology-history" element={<ToVersionsTab />} />}
          {shown("/analysis") && <Route path="analysis" element={<Loading><AnalysisPage /></Loading>} />}
          {shown("/stats") && <Route path="stats" element={<Loading><StatsPage /></Loading>} />}
          <Route path="*" element={<NotFoundPage />} />
        </Route>
      </Routes>
    </BrowserRouter>
  );
}
