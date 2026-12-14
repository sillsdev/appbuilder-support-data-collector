<script lang="ts">
  import { Events } from "@wailsio/runtime";
  import { onMount } from "svelte";
  import { UploadService } from "../../../bindings/github.com/sillsdev/appbuilder-support-data-collector";
  import { getSelectedProjectDataItems } from "../../components/projectData";
  import { m } from "../../lib/paraglide/messages.js";
  import { upload } from "../state.svelte";

  type UploadPhase = "compressing" | "uploading" | "complete" | "error" | "cancelled";

  interface UploadProgressEvent {
    uploadId: string;
    phase: "compressing" | "uploading";
    fileNames?: string[];
  }

  const progressEventName = "upload:progress";

  let phase = $state<UploadPhase>("compressing");
  let running = $state(true);
  // The file names compressed so far, one per line. Go sends them in batches, and appending
  // each batch keeps the work linear in the number of files.
  let progressText = $state("");
  let uploadError = $state("");
  let cancellationRequested = $state(false);
  // Identifies this page's upload, so events from an earlier upload that is still finishing are ignored.
  let uploadId = "";
  let progressLog: HTMLTextAreaElement | undefined;

  function isUploadProgressEvent(data: unknown): data is UploadProgressEvent {
    if (typeof data !== "object" || data === null || !("phase" in data)) {
      return false;
    }

    return (
      "uploadId" in data &&
      typeof data.uploadId === "string" &&
      (data.phase === "compressing" || data.phase === "uploading") &&
      (!("fileNames" in data) ||
        (Array.isArray(data.fileNames) && data.fileNames.every((name) => typeof name === "string")))
    );
  }

  function errorMessage(error: unknown): string {
    return error instanceof Error ? error.message : String(error);
  }

  function displayedError(): string {
    if (uploadError === "upload_cancelled") return m.upload_cancelled();
    if (uploadError === "upload_token_expired") return m.upload_token_expired();
    if (uploadError === "upload_in_progress") return m.upload_in_progress();
    return uploadError;
  }

  async function startUpload(): Promise<void> {
    const project = upload.project;
    if (!project) {
      uploadError = m.upload_project_unavailable();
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
    progressText = "";
    uploadError = "";
    cancellationRequested = false;
    uploadId = `${Date.now()}-${Math.random().toString(36).slice(2)}`;

    try {
      // Cancel goes through CancelUpload rather than the promise, so this always gets Go's
      // real outcome: an upload cancelled too late to stop still reports that it completed.
      await UploadService.UploadSupportData(
        uploadId,
        project.folder,
        selectedItems.map((item) => item.id),
      );
      phase = "complete";
    } catch (error) {
      const message = errorMessage(error);
      if (message === "upload_cancelled") {
        phase = "cancelled";
        uploadError = "upload_cancelled";
      } else {
        phase = "error";
        uploadError = message;
        if (message === "upload_token_expired") upload.accessGrantedFor = "";
      }
    } finally {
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
    return phase !== "complete" && !cancellationRequested;
  }

  export function onCancel(): boolean {
    if (!running) return true;

    cancellationRequested = true;
    void UploadService.CancelUpload(uploadId);
    return false;
  }

  onMount(() => {
    const unsubscribe = Events.On(progressEventName, ({ data }) => {
      if (!isUploadProgressEvent(data) || data.uploadId !== uploadId || !running) return;

      if (data.phase === "uploading") {
        phase = "uploading";
      } else if (data.fileNames?.length) {
        progressText += (progressText ? "\n" : "") + data.fileNames.join("\n");
      }
    });

    void startUpload();

    return () => {
      unsubscribe();
      if (running) void UploadService.CancelUpload(uploadId);
    };
  });

  $effect(() => {
    progressText;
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
  >{progressText}</textarea>
</section>

{#if phase === "complete"}
  <section class="mt-4 rounded-box border border-success bg-base-200 p-4" aria-live="polite">
    <h3 class="text-sm font-semibold text-success">{m.complete_page_title()}</h3>
    <p class="mt-2 text-sm text-base-content/70">{m.complete_page_subtitle()}</p>
  </section>
{/if}
