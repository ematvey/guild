import { HugeiconsIcon, type IconSvgElement } from "@hugeicons/react";
import { forwardRef, type ComponentPropsWithoutRef } from "react";

/** Default stroke width for Guild icons on Hugeicons's 24px viewBox.
 *  1.85 reads crisply at 14px–16px next to Inter Variable without feeling thin. */
export const ICON_STROKE_WIDTH = 1.85;

export type IconData = IconSvgElement;

export type IconProps = Omit<ComponentPropsWithoutRef<typeof HugeiconsIcon>, "icon"> & {
  icon: IconData;
};

/** Renders a Hugeicons glyph with Guild's standard 1em sizing and uniform stroke weight. */
export const Icon = forwardRef<SVGSVGElement, IconProps>(function Icon(
  { size = "1em", strokeWidth = ICON_STROKE_WIDTH, ...props },
  ref,
) {
  return <HugeiconsIcon ref={ref} size={size} strokeWidth={strokeWidth} {...props} />;
});
