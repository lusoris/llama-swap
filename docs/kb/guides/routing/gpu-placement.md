---
title: Placing models on the GPU with the most free memory
summary: Turn on routing.placement so each model start is placed on a measured GPU and restricted to it, and what fails closed.
category: guides
tags: [routing, placement, gpu, vram, multi-gpu, cuda, rocm, intel, arbiter]
config_keys: [routing, routing.placement, performance]
updated: 2026-10-16
---

# Placing models on the GPU with the most free memory

By default llama-swap leaves device choice to the model command. With
`routing.placement: true`, every model start is placed by the arbiter: of the
GPUs that fit the model, it picks the one with the most measured free memory,
and starts the model restricted to that GPU.

```yaml
performance:
  every: 5s

routing:
  placement: true
```

The setting defaults to `false`; with it off nothing changes.

## What it does on each start

1. After the models being evicted have stopped, it waits for a GPU reading
   taken after that moment, so freed memory is counted.
2. It picks a device. A model seen before needs the memory it used last time; a
   model never seen is placed on the emptiest device, and that device is held
   for it until the model is ready.
3. It starts the model with the vendor's visibility variable for that device,
   for that one start only:

   | vendor | variable set |
   | --- | --- |
   | NVIDIA | `CUDA_VISIBLE_DEVICES=<GPU UUID from nvidia-smi>` |
   | AMD | `ROCR_VISIBLE_DEVICES=<ROCm UUID, else the rocm-smi index>` |
   | Intel | `ZE_AFFINITY_MASK=<ordinal>` and `ZE_ENABLE_PCI_ID_DEVICE_ORDER=1` |

   The variable is added after the model's own `env`, so it wins over a
   `CUDA_VISIBLE_DEVICES` you set there.
4. When the model is ready it measures how much memory the device gained and
   remembers it as the model's footprint.

## What goes wrong

Placement fails closed. The request that triggered the start gets an error and
the model is not started, never started anywhere else:

- **Memory cannot be read.** The performance monitor is off, has no reading
  yet, or the reading is too old. `performance.disabled: true` together with
  `routing.placement: true` is refused when the config loads.
- **No device fits.** Every GPU has less free memory than the model needed
  last time. Unload something or add a device.
- **Unknown vendor.** The collector did not say which vendor a GPU is. This
  is the case for Apple, Windows and LACT-reported GPUs: their start fails
  with a `placement: cannot build device visibility` error.

Placement only restricts devices through the variables above. A backend that
ignores them, such as a Vulkan build, may still see every GPU.

The pool and the devices as placement sees them are at `GET /api/arbiter/pool`.
