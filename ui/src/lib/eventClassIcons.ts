import type { Component } from 'svelte';
import {
  Power, CircleArrowUp, CircleSlash, Activity, Cpu, ClipboardList, Link, Database,
  Upload, Download, PackageCheck, Container, LifeBuoy, Footprints, Cloud, Eraser,
  Wrench, Puzzle, MemoryStick, CircleDot,
} from 'lucide-svelte';

// Worker event classes as icons: the events panel shows the icon and puts
// the class name in its tooltip. A class missing here gets the dot.
const icons: Record<string, Component<any>> = {
  lifecycle: Power,
  upgrade_requested: CircleArrowUp,
  upgrade_cancelled: CircleSlash,
  phase: Activity,
  runtime: Cpu,
  task: ClipboardList,
  resource_link: Link,
  resource_change: Database,
  upload: Upload,
  download: Download,
  download_completion: PackageCheck,
  docker: Container,
  recovery: LifeBuoy,
  trace: Footprints,
  rclone: Cloud,
  cleanup: Eraser,
  install: Wrench,
  fit: Puzzle,
  gpu_count_mismatch: MemoryStick,
};

export function eventClassIcon(eventClass: string): Component<any> {
  return icons[eventClass] ?? CircleDot;
}
