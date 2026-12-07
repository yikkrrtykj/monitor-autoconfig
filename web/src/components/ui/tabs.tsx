import * as TabsPrimitive from "@radix-ui/react-tabs";
import { cn } from "@/lib/utils";
import type { ComponentProps } from "react";

export const Tabs = TabsPrimitive.Root;
export function TabsList({ className, ...p }: ComponentProps<typeof TabsPrimitive.List>) {
  return <TabsPrimitive.List className={cn("flex flex-wrap gap-1 border-b border-bg-3", className)} {...p} />;
}
export function TabsTrigger({ className, ...p }: ComponentProps<typeof TabsPrimitive.Trigger>) {
  return (
    <TabsPrimitive.Trigger
      className={cn("-mb-px border-b-2 border-transparent px-3 py-1.5 text-sm text-slate-400 data-[state=active]:border-sky-400 data-[state=active]:text-slate-100", className)}
      {...p}
    />
  );
}
export const TabsContent = TabsPrimitive.Content;
