<script lang="ts">
  import { Events } from "@wailsio/runtime";
  import { onMount } from "svelte";
  import { UploadService } from "../../../bindings/github.com/sillsdev/appbuilder-support-data-collector";
  import { getSelectedProjectDataItems } from "../../components/projectData";
  import { m } from "../../lib/paraglide/messages.js";
  import { upload } from "../state.svelte";

  type UploadPhase = "compressing" | "uploading" | "complete" | "error" | "cancelled";

  interface UploadProgressEvent {
    phase: "compressing" | "uploading";
    fileName?: string;
  }

  const progressEventName = "upload:progress";

  let phase = $state<UploadPhase>("compressing");
  let running = $state(true);
  let fileNames = $state<string[]>([]);
  let uploadError = $state("");
  let activeRequest: ReturnType<typeof UploadService.UploadSupportData> | undefined;
  let cancellationRequested = false;
  let progressLog: HTMLTextAreaElement | undefined;

  function isUploadProgressEvent(data: unknown): data is UploadProgressEvent {
    if (typeof data !== "object" || data === null || !("phase" in data)) {
      return false;
    }

    return (
      (data.phase === "compressing" || data.phase === "uploading") &&
      (!("fileName" in data) || typeof data.fileName === "string")
    );
  }

  function errorMessage(error: unknown): string {
    return error instanceof Error ? error.message : String(error);
  }

  function displayedError(): string {
    if (uploadError === "upload_cancelled") return m.upload_cancelled();
    if (uploadError === "upload_token_expired") return m.upload_token_expired();
    return uploadError;
  }

  async function startUpload(): Promise<void> {
    const project = upload.project;
    if (!project) {
      uploadError = "Project information is not available.";
      phase = "error";
      running = false;
      return;
    }

    const selectedItems = getSelectedProjectDataItems(upload.selectedProjectData, project);
    if (selectedItems.length === 0) {
      uploadError = m.upload_data_empty();
      phase = "error";
      running = false;
      return;
    }

    phase = "compressing";
    fileNames = [];
    uploadError = "";
    cancellationRequested = false;

    let request: ReturnType<typeof UploadService.UploadSupportData> | undefined;
    try {
      request = UploadService.UploadSupportData(
        project.folder,
        selectedItems.map((item) => item.id),
      );
      activeRequest = request;
      await request;
      phase = cancellationRequested ? "cancelled" : "complete";
      if (cancellationRequested) uploadError = "upload_cancelled";
    } catch (error) {
      const message = errorMessage(error);
      if (cancellationRequested || message === "upload_cancelled") {
        phase = "cancelled";
        uploadError = "upload_cancelled";
      } else {
        phase = "error";
        uploadError = message;
        if (message === "upload_token_expired") upload.accessGrantedFor = "";
      }
    } finally {
      if (activeRequest === request) activeRequest = undefined;
      running = false;
    }
  }

  export function canBack(): boolean {
    return !running && (phase === "error" || phase === "cancelled");
  }

  export function canNext(): boolean {
    return phase === "complete";
  }

  export function canCancel(): boolean {
    return phase !== "complete";
  }

  export function onCancel(): boolean {
    if (!running) return true;

    cancellationRequested = true;
    phase = "cancelled";
    uploadError = "upload_cancelled";
    activeRequest?.cancel();
    return false;
  }

  onMount(() => {
    const unsubscribe = Events.On(progressEventName, ({ data }) => {
      if (!isUploadProgressEvent(data) || !running || cancellationRequested) return;

      if (data.phase === "uploading") {
        phase = "uploading";
      } else if (data.fileName) {
        fileNames = [...fileNames, data.fileName];
      }
    });

    void startUpload();

    return () => {
      unsubscribe();
      activeRequest?.cancel();
    };
  });

  $effect(() => {
    fileNames.length;
    if (progressLog) progressLog.scrollTop = progressLog.scrollHeight;
  });
</script>

<section class="rounded-box border border-base-300 bg-base-200 p-4" aria-busy={running}>
  <h3 class="mb-3 text-sm font-semibold">{m.upload_progress()}</h3>

  {#if phase === "compressing" || phase === "uploading"}
    <p class="mb-3 flex items-center gap-2 text-sm text-base-content/70" role="status">
      <span class="dy-loading dy-loading-spinner dy-loading-sm"></span>
      {phase === "compressing" ? m.upload_compressing() : m.upload_sending()}
    </p>
  {:else if phase === "cancelled" || phase === "error"}
    <p class="mb-3 text-sm text-error" role="alert">{displayedError()}</p>
  {/if}

  <textarea
    bind:this={progressLog}
    class="dy-textarea h-48 w-full resize-none font-mono text-sm leading-6"
    readonly
    aria-label={m.upload_progress_aria()}
  >{fileNames.join("\n")}</textarea>
</section>

{#if phase === "complete"}
  <section class="mt-4 rounded-box border border-success bg-base-200 p-4" aria-live="polite">
    <h3 class="text-sm font-semibold text-success">{m.complete_page_title()}</h3>
    <p class="mt-2 text-sm text-base-content/70">{m.complete_page_subtitle()}</p>
  </section>
{/if}
