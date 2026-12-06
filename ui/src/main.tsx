import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "@tanstack/react-router";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { TooltipProvider } from "@/components/ui/tooltip";
import { watchAnswers } from "./lib/asks";
import { pauseWhenIdle } from "./lib/idle";
import { ProjectProvider } from "./lib/project";
import { router } from "./router";
import "./styles.css";

const queryClient = new QueryClient({
  defaultOptions: { queries: { staleTime: 500, retry: 2 } },
});
watchAnswers(queryClient);
pauseWhenIdle();

const el = document.getElementById("root");
if (!el) throw new Error("index.html has no #root");

createRoot(el).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <ProjectProvider>
          <RouterProvider router={router} />
        </ProjectProvider>
      </TooltipProvider>
    </QueryClientProvider>
  </StrictMode>,
);
