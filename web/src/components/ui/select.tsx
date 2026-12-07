import * as SelectPrimitive from "@radix-ui/react-select";
import { Check, ChevronDown } from "lucide-react";
import { cn } from "@/lib/utils";

// shadcn/ui Select on Radix (keyboard and screen-reader accessible).
export function Select({
  value,
  onValueChange,
  options,
  label,
  testId,
  className,
}: {
  value: string;
  onValueChange: (v: string) => void;
  options: { value: string; label: string }[];
  label: string;
  testId?: string;
  className?: string;
}) {
  return (
    <SelectPrimitive.Root value={value} onValueChange={onValueChange}>
      <SelectPrimitive.Trigger
        aria-label={label}
        data-testid={testId}
        className={cn("inline-flex h-8 min-w-[7rem] items-center justify-between gap-2 rounded border border-bg-3 bg-bg-1 px-2 text-sm text-slate-200", className)}
      >
        <SelectPrimitive.Value />
        <SelectPrimitive.Icon>
          <ChevronDown className="h-4 w-4 opacity-60" aria-hidden />
        </SelectPrimitive.Icon>
      </SelectPrimitive.Trigger>
      <SelectPrimitive.Portal>
        <SelectPrimitive.Content position="popper" sideOffset={4} className="z-50 min-w-[8rem] overflow-hidden rounded border border-bg-3 bg-bg-2 text-sm text-slate-200 shadow-lg">
          <SelectPrimitive.Viewport className="p-1">
            {options.map((o) => (
              <SelectPrimitive.Item
                key={o.value}
                value={o.value}
                data-testid={testId ? `${testId}-${o.value}` : undefined}
                className="relative flex cursor-default select-none items-center rounded py-1 pl-6 pr-2 outline-none data-[highlighted]:bg-bg-3"
              >
                <SelectPrimitive.ItemIndicator className="absolute left-1.5">
                  <Check className="h-3.5 w-3.5" aria-hidden />
                </SelectPrimitive.ItemIndicator>
                <SelectPrimitive.ItemText>{o.label}</SelectPrimitive.ItemText>
              </SelectPrimitive.Item>
            ))}
          </SelectPrimitive.Viewport>
        </SelectPrimitive.Content>
      </SelectPrimitive.Portal>
    </SelectPrimitive.Root>
  );
}
