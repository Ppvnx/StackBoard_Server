#!/usr/bin/env python3
"""
Split a sprite sheet of game icons into individual 256x256 PNGs
with transparent backgrounds.

Usage:
    python3 split_icons.py <input_image> [--size 256] [--outdir ./out] [--prefix icon]

The script automatically detects individual icons:
  1. Detects the background color from corners
  2. Flood-fills from edges to create a background mask
  3. Finds connected components via scipy, merges small fragments using
     pixel-level dilation (no bounding boxes)
  4. Centers each icon in a 256x256 canvas with transparent background
  5. Sorts icons left-to-right, top-to-bottom
"""

import argparse
import os
import sys
from collections import deque
from PIL import Image
import numpy as np


def detect_bg_color(pixels: np.ndarray, sample_size: int = 20) -> np.ndarray:
    """Sample all four corners to detect background color."""
    h, w = pixels.shape[:2]
    corners = np.concatenate([
        pixels[:sample_size, :sample_size].reshape(-1, 3),
        pixels[:sample_size, -sample_size:].reshape(-1, 3),
        pixels[-sample_size:, :sample_size].reshape(-1, 3),
        pixels[-sample_size:, -sample_size:].reshape(-1, 3),
    ])
    return np.median(corners, axis=0).astype(float)


def flood_fill_background(pixels: np.ndarray, bg_color: np.ndarray, tolerance: float) -> np.ndarray:
    """Flood-fill from image edges to find all background pixels.

    Returns a boolean mask where True = background.
    """
    h, w = pixels.shape[:2]
    rgb = pixels[:, :, :3].astype(float)

    dist = np.sqrt(np.sum((rgb - bg_color) ** 2, axis=2))
    bg_like = dist < tolerance

    visited = np.zeros((h, w), dtype=bool)
    queue = deque()

    # Seed from all edge pixels that look like background
    for x in range(w):
        for y in (0, h - 1):
            if bg_like[y, x] and not visited[y, x]:
                visited[y, x] = True
                queue.append((y, x))
    for y in range(h):
        for x in (0, w - 1):
            if bg_like[y, x] and not visited[y, x]:
                visited[y, x] = True
                queue.append((y, x))

    while queue:
        cy, cx = queue.popleft()
        for dy, dx in ((-1, 0), (1, 0), (0, -1), (0, 1)):
            ny, nx = cy + dy, cx + dx
            if 0 <= ny < h and 0 <= nx < w and not visited[ny, nx] and bg_like[ny, nx]:
                visited[ny, nx] = True
                queue.append((ny, nx))

    return visited


def find_icons(foreground: np.ndarray, min_area: int = 100,
               merge_gap: int = 5) -> list[np.ndarray]:
    """Find individual icons as pixel masks using connected components.

    Pipeline:
      1. Label connected components via scipy.
      2. Merge tiny fragments into nearby icons using pixel-level dilation
         (NOT bounding-box overlap). Two substantial blobs that happen to
         have overlapping bounding boxes (e.g. interlocked C shapes) are
         never merged — only actual pixel proximity counts.
      3. Return a list of boolean masks, one per icon.
    """
    from scipy.ndimage import label as ndlabel, binary_dilation

    # Step 1: label connected components
    labeled, num_features = ndlabel(foreground)
    if num_features == 0:
        return []

    # Collect per-component masks and areas
    components = []  # list of (mask, area)
    for i in range(1, num_features + 1):
        mask = (labeled == i)
        area = int(np.sum(mask))
        if area >= min_area:
            components.append(mask)

    if not components:
        return []

    # Step 2: merge small fragments into nearby icons via pixel dilation
    areas = sorted(int(np.sum(m)) for m in components)
    med_area = areas[len(areas) // 2]
    min_substantial = med_area * 0.25  # fragments below this get merged

    # Build dilation kernel
    struct = np.ones((merge_gap * 2 + 1, merge_gap * 2 + 1), dtype=bool)

    changed = True
    while changed:
        changed = False
        new_components = []
        used = [False] * len(components)

        for i in range(len(components)):
            if used[i]:
                continue
            mask_i = components[i]
            area_i = int(np.sum(mask_i))

            for j in range(i + 1, len(components)):
                if used[j]:
                    continue
                mask_j = components[j]
                area_j = int(np.sum(mask_j))

                # Only merge if at least one is a small fragment
                if area_i > min_substantial and area_j > min_substantial:
                    continue

                # Check actual pixel proximity: dilate smaller mask, check overlap
                smaller = mask_j if area_j <= area_i else mask_i
                larger = mask_i if area_j <= area_i else mask_j
                dilated = binary_dilation(smaller, structure=struct)
                if np.any(dilated & larger):
                    # Merge j into i
                    mask_i = mask_i | mask_j
                    area_i = int(np.sum(mask_i))
                    used[j] = True
                    changed = True

            new_components.append(mask_i)
            used[i] = True

        components = new_components

    return components



def sort_masks(masks: list[np.ndarray]) -> list[tuple[np.ndarray, int, int, int, int]]:
    """Sort icon masks left-to-right, top-to-bottom.

    Returns list of (mask, x0, y0, x1, y1) sorted by row then column.
    """
    if not masks:
        return []

    # Compute bounding box for each mask
    items = []
    for mask in masks:
        ys, xs = np.where(mask)
        x0, y0 = int(np.min(xs)), int(np.min(ys))
        x1, y1 = int(np.max(xs)), int(np.max(ys))
        cy = (y0 + y1) / 2
        items.append((mask, x0, y0, x1, y1, cy))

    items.sort(key=lambda x: x[5])  # sort by center Y

    # Group into rows
    rows = []
    current_row = [items[0]]
    for i in range(1, len(items)):
        item = items[i]
        _, _, prev_y0, _, prev_y1, prev_cy = current_row[-1]
        avg_h = np.mean([(it[4] - it[2]) for it in current_row])
        if abs(item[5] - prev_cy) < avg_h * 0.4:
            current_row.append(item)
        else:
            rows.append(current_row)
            current_row = [item]
    rows.append(current_row)

    # Sort each row by X, flatten
    result = []
    for row in rows:
        row.sort(key=lambda x: x[1])  # sort by x0
        result.extend([(m, x0, y0, x1, y1) for m, x0, y0, x1, y1, _ in row])

    return result


def clean_fringe(icon: Image.Image, bg_color: np.ndarray, erode_px: int = 1) -> Image.Image:
    """Remove JPEG fringe artifacts around icon edges.

    1. Erode the alpha mask by erode_px to cut off the outermost fringe pixels.
    2. Apply a smooth feathered edge (gaussian blur on alpha) for anti-aliasing.
    3. De-fringe: for semi-transparent edge pixels, shift their color away from
       the background color toward the nearest opaque pixel color.
    """
    arr = np.array(icon)
    if arr.shape[2] < 4:
        return icon

    alpha = arr[:, :, 3].astype(float)

    from scipy.ndimage import minimum_filter, gaussian_filter

    # Light erode: shrink alpha by 1px to remove the worst fringe
    eroded = minimum_filter(alpha, size=erode_px * 2 + 1)

    # Gentle smooth for anti-aliasing (small sigma to avoid eating the outline)
    smoothed = gaussian_filter(eroded, sigma=0.5)

    # Clamp
    smoothed = np.clip(smoothed, 0, 255)

    # De-fringe: for semi-transparent pixels, shift RGB away from bg color
    # toward the average color of nearby opaque pixels
    mask_edge = (smoothed > 0) & (smoothed < 240)
    if np.any(mask_edge):
        rgb = arr[:, :, :3].astype(float)
        bg = bg_color.reshape(1, 1, 3)

        # Estimate the "true" color by removing background contamination
        # pixel = alpha * fg + (1-alpha) * bg  =>  fg = (pixel - (1-a)*bg) / a
        a_norm = np.clip(alpha / 255.0, 0.01, 1.0)[:, :, np.newaxis]
        decontaminated = (rgb - (1.0 - a_norm) * bg) / a_norm
        decontaminated = np.clip(decontaminated, 0, 255)

        # Only apply to edge pixels
        for c in range(3):
            ch = arr[:, :, c].astype(float)
            ch[mask_edge] = decontaminated[:, :, c][mask_edge]
            arr[:, :, c] = np.clip(ch, 0, 255).astype(np.uint8)

    arr[:, :, 3] = smoothed.astype(np.uint8)
    return Image.fromarray(arr)


def center_on_canvas(img: Image.Image, size: int) -> Image.Image:
    """Center the image on a square transparent canvas, scaling if needed."""
    w, h = img.size
    if w > size or h > size:
        scale = min(size / w, size / h)
        img = img.resize((int(w * scale), int(h * scale)), Image.LANCZOS)

    canvas = Image.new('RGBA', (size, size), (0, 0, 0, 0))
    w, h = img.size
    canvas.paste(img, ((size - w) // 2, (size - h) // 2), img)
    return canvas


def main():
    parser = argparse.ArgumentParser(description='Auto-detect and split icons from a sprite sheet')
    parser.add_argument('input', help='Input image path')
    parser.add_argument('--size', type=int, default=256, help='Output icon size (default: 256)')
    parser.add_argument('--tolerance', type=int, default=45, help='Background removal tolerance (default: 45)')
    parser.add_argument('--min-area', type=int, default=200, help='Minimum blob area in pixels (default: 200)')
    parser.add_argument('--merge-gap', type=int, default=5, help='Max gap to merge nearby blobs (default: 5)')
    parser.add_argument('--padding', type=int, default=2, help='Padding around each icon (default: 2)')
    parser.add_argument('--start', type=int, default=1, help='Starting index for output filenames (default: 1)')
    parser.add_argument('--outdir', default=None, help='Output directory (default: same as input)')
    parser.add_argument('--prefix', default='icon', help='Output filename prefix (default: icon)')
    args = parser.parse_args()

    img = Image.open(args.input).convert('RGB')
    pixels = np.array(img)
    h, w = pixels.shape[:2]
    print(f'Input: {w}x{h}')

    outdir = args.outdir or os.path.dirname(args.input) or '.'
    os.makedirs(outdir, exist_ok=True)

    # Step 1: Detect background
    bg_color = detect_bg_color(pixels)
    print(f'Background: RGB({bg_color[0]:.0f}, {bg_color[1]:.0f}, {bg_color[2]:.0f})')

    # Step 2: Flood-fill to find background mask
    bg_mask = flood_fill_background(pixels, bg_color, args.tolerance)
    foreground = ~bg_mask
    fg_count = np.sum(foreground)
    print(f'Foreground pixels: {fg_count:,} / {w * h:,} ({100 * fg_count / (w * h):.1f}%)')

    # Step 3: Find icons using pixel-level connected components + merge
    masks = find_icons(foreground, args.min_area, args.merge_gap)
    print(f'Icons found: {len(masks)}')

    # Step 4: Sort top-to-bottom, left-to-right
    sorted_icons = sort_masks(masks)

    # Step 5: Crop and save each icon
    pad = args.padding
    for i, (mask, x0, y0, x1, y1) in enumerate(sorted_icons):
        # Add padding, clamped to image bounds
        cx0 = max(0, x0 - pad)
        cy0 = max(0, y0 - pad)
        cx1 = min(w, x1 + pad + 1)
        cy1 = min(h, y1 + pad + 1)

        # Per-pixel extraction using mask
        crop_rgb = pixels[cy0:cy1, cx0:cx1, :3]
        crop_mask = mask[cy0:cy1, cx0:cx1]
        crop_alpha = np.where(crop_mask, 255, 0).astype(np.uint8)
        crop_rgba = np.dstack([crop_rgb, crop_alpha])
        icon = Image.fromarray(crop_rgba)

        icon = clean_fringe(icon, bg_color, erode_px=1)
        icon = center_on_canvas(icon, args.size)

        idx = i + args.start
        out_path = os.path.join(outdir, f'{args.prefix}_{idx:02d}.png')
        icon.save(out_path, 'PNG')

        bw, bh = cx1 - cx0, cy1 - cy0
        print(f'  [{idx:2d}] {bw}x{bh} at ({cx0},{cy0}) -> {out_path}')

    print(f'\nDone: {len(sorted_icons)} icons saved to {outdir}/')


if __name__ == '__main__':
    main()
