<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
import { getJobs, delWorker, delJob } from '../lib/api';
  import { wsClient } from '../lib/wsClient';
  import WorkerCompo from '../components/WorkerCompo.svelte';
  import CreateForm from '../components/CreateForm.svelte';
  import JobCompo from '../components/JobsCompo.svelte';
  import AlertBanner from '../components/AlertBanner.svelte';
  import '../styles/dashboard.css';


  /**
   * Array of currently displayed jobs
   * @type {Array<Object>}
   */
  let jobs = $state([]);

  /**
   * Array of pending jobs waiting to be loaded
   * @type {Array<Object>}
   */
  let pendingJobs = [];

  /**
   * Flag indicating if more jobs are available to load
   * @type {boolean}
   */
  let hasMoreJobs = $state(true);

  /**
   * Loading state flag
   * @type {boolean}
   */
  let isLoading = $state(false);

  /**
   * Reference to the jobs container DOM element
   * @type {HTMLDivElement}
   */
  let jobsContainer: HTMLDivElement = $state();

  /**
   * Flag indicating if the jobs container is scrolled to top
   * @type {boolean}
   */
  let isScrolledToTop = true;

  /**
   * Count of new jobs available
   * @type {number}
   */
  let newJobsCount = $state(0);

  /**
   * Flag to show new jobs notification
   * @type {boolean}
   */
  let showNewJobsNotification = $state(false);

  /**
   * Number of jobs to load at once
   * @type {number}
   * @constant
   */
  const JOBS_CHUNK_SIZE = 25;

  /**
   * Function to unsubscribe from WebSocket messages
   * @type {() => void}
   */
  let unsubscribeWS: (() => void) | null = null;

  /**
   * Success message to display
   * @type {string}
   */
  let successMessage: string = '';

  /**
   * Timeout reference for clearing messages
   * @type {NodeJS.Timeout}
   */
  let alertTimeout: NodeJS.Timeout;

  /**
   * Active operator-facing alerts derived from the loaded jobs.
   * Currently only auth — extend this when more emergency types
   * become surface-worthy. Recompute reactively whenever jobs
   * changes (WS pushes update the array). See AlertBanner.svelte.
   */
  let alerts = $derived((() => {
    const out: Array<{ class: 'auth' | 'capacity' | 'quota' | 'warning' | 'info'; title: string; body?: string }> = [];
    if (!jobs || jobs.length === 0) return out;
    const oneHourAgo = Date.now() - 60 * 60 * 1000;
    const isRecentFailure = (j: any) =>
      j.status === 'F' &&
      j.errorClass &&
      j.modifiedAt &&
      new Date(j.modifiedAt).getTime() > oneHourAgo;

    if (jobs.some((j: any) => isRecentFailure(j) && j.errorClass === 'auth')) {
      out.push({
        class: 'auth',
        title: '🚨 Provider authentication failed — recruitment and deletion are blocked',
        body: 'A cloud provider rejected our credentials in the last hour. Rotate the service principal secret (Azure: Microsoft Entra ID → App registrations → your scitq SP → Certificates & secrets), update /etc/scitq.yaml, then `sudo systemctl restart scitq`.',
      });
    }
    return out;
  })());

  /**
   * Component lifecycle hook that runs on mount
   * Fetches initial data and subscribes to WebSocket messages
   * @async
   */
  onMount(async () => {
    jobs = await getJobs(JOBS_CHUNK_SIZE, 0);
    unsubscribeWS = wsClient.subscribeWithTopics({ job: [] }, handleMessage);
  });

  /**
   * Component lifecycle hook that runs on destroy
   * Unsubscribes from WebSocket messages
   */
  onDestroy(() => {
    if (unsubscribeWS) { unsubscribeWS(); unsubscribeWS = null; }
  });

  // Fields a job.updated event may carry; each present one replaces the
  // row's value, the others stay as they are.
  const JOB_UPDATE_FIELDS = ['status', 'progression', 'errorClass', 'errorMessage', 'log', 'modifiedAt'];

  /**
   * Applies job events to the job list, its only source of truth: rows are
   * inserted complete (the created event carries the full row), updated in
   * place field by field, and removed.
   */
  function handleMessage(message) {
    if (message?.type !== 'job') return;
    const id = message.id;
    const p = message.payload || {};
    switch (message.action) {
      case 'created':
        if (jobs.some(j => j.jobId === id) || pendingJobs.some(j => j.jobId === id)) return;
        if (isScrolledToTop) {
          jobs = [p, ...jobs];
        } else {
          pendingJobs = [p, ...pendingJobs];
          newJobsCount = pendingJobs.length;
          showNewJobsNotification = true;
        }
        return;
      case 'updated': {
        const patch = Object.fromEntries(JOB_UPDATE_FIELDS.filter(k => p[k] !== undefined).map(k => [k, p[k]]));
        const merge = (list) => list.map(j => j.jobId === id ? { ...j, ...patch } : j);
        jobs = merge(jobs);
        pendingJobs = merge(pendingJobs);
        return;
      }
      case 'deleted':
        jobs = jobs.filter(j => j.jobId !== id);
        pendingJobs = pendingJobs.filter(j => j.jobId !== id);
        newJobsCount = pendingJobs.length;
        showNewJobsNotification = newJobsCount > 0;
        return;
    }
  }

  /**
   * Handles scroll events on jobs container
   * @async
   */
  async function handleScroll() {
    if (!jobsContainer || isLoading) return;

    const { scrollTop, scrollHeight, clientHeight } = jobsContainer;
    isScrolledToTop = scrollTop <= 20;

    if (isScrolledToTop && showNewJobsNotification) {
      loadNewJobs();
    }

    const threshold = 150;
    const distanceFromBottom = scrollHeight - (scrollTop + clientHeight);

    if (distanceFromBottom <= threshold && hasMoreJobs && !isLoading) {
      await loadMoreJobs();
    }
  }

  /**
   * Loads pending jobs into the main jobs list
   */
  function loadNewJobs() {
    jobs = [...pendingJobs, ...jobs];
    pendingJobs = [];
    newJobsCount = 0;
    showNewJobsNotification = false;

    if (jobsContainer) {
      jobsContainer.scrollTo({ top: 0, behavior: 'smooth' });
    }
  }

  /**
   * Loads additional jobs when scrolling near bottom
   * @async
   */
  async function loadMoreJobs() {
    isLoading = true;
    try {
      const newJobs = await getJobs(JOBS_CHUNK_SIZE, jobs.length);
      if (newJobs.length === 0) {
        hasMoreJobs = false;
      } else {
        jobs = [...jobs, ...newJobs];
      }
    } catch (err) {
      console.error('Failed to load more jobs:', err);
    } finally {
      isLoading = false;
    }
  }

</script>

<!-- Page-level scroll wrapper -->
<div class="dashboard-scroll-wrapper">
  <!-- Main dashboard container -->
  <div class="dashboard-content" data-testid="dashboard-page">
  <!-- Operator-facing alerts (e.g. provider auth failure) -->
  <AlertBanner {alerts} />
  <!-- Workers section -->
  <div class="dashboard-worker-section">
    <WorkerCompo />
  </div>

  <!-- Success message display -->
  {#if successMessage}
    <div class="alert-success">{successMessage}</div>
  {/if}

  <!-- Bottom section with jobs and create form -->
  <div class="dashboard-bottom-div">
    <!-- Jobs container with scroll handling -->
    <div class="dashboard-job-section" bind:this={jobsContainer} onscroll={handleScroll} data-testid="jobs-container">
      <!-- New jobs notification -->
      {#if showNewJobsNotification}
        <button
          class="new-jobs-notification"
          onclick={loadNewJobs}
          aria-label={`Show ${newJobsCount} new job${newJobsCount > 1 ? 's' : ''}`}
          data-testid="new-jobs-notification"
        >
          {newJobsCount} new job{newJobsCount > 1 ? 's' : ''} available
          <span class="show-new-btn">Show</span>
        </button>
      {/if}

      <!-- Jobs component -->
      <JobCompo bind:jobs />

      <!-- Loading indicators -->
      {#if isLoading}
        <div class="loading-indicator">Loading...</div>
      {:else if !hasMoreJobs}
        <p class="workerCompo-empty-state">No more jobs.</p>
      {/if}
    </div>

    <!-- Worker creation form section -->
    <div class="dashboard-add-worker-section">
      <CreateForm/>
    </div>
  </div>
    </div> <!-- end dashboard-content -->
</div> <!-- end dashboard-scroll-wrapper -->

<style>
  .dashboard-scroll-wrapper {
    height: 100vh;
    overflow-y: auto;
  }
</style>