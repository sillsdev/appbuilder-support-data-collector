import type { WizardPageDef } from "../wizard/types";
import ProjectPage from "./pages/ProjectPage.svelte";
import ProjectDataPage from "./pages/ProjectDataPage.svelte";
import UploadPage from "./pages/UploadPage.svelte";
import UploadProgressPage from "./pages/UploadProgressPage.svelte";
import { m } from "../lib/paraglide/messages.js";

/** The pages of the upload wizard, in order. */
export const pages: WizardPageDef[] = [
  {
    id: "project",
    title: () => m.project_page_title(),
    subtitle: () => m.project_page_subtitle(),
    component: ProjectPage,
  },
  {
    id: "project-data",
    title: () => m.project_data_page_title(),
    subtitle: () => m.project_data_page_subtitle(),
    component: ProjectDataPage,
  },
  {
    id: "upload",
    title: () => m.upload_page_title(),
    subtitle: () => m.upload_page_subtitle(),
    component: UploadPage,
  },
  {
    id: "upload-progress",
    title: () => m.uploading_support_data(),
    subtitle: () => m.upload_wait(),
    component: UploadProgressPage,
  },
];
