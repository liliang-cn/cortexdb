// three-render-objects statically imports WebGPURenderer from "three/webgpu"
// solely for its optional { useWebGPU: true } mode. The live view uses
// WebGLRenderer, so aliasing "three/webgpu" here keeps ~690 kB of unused
// WebGPU/TSL runtime out of the embedded Go binary.
export class WebGPURenderer {
  constructor() {
    throw new Error("WebGPURenderer is not bundled in the live view");
  }
}
