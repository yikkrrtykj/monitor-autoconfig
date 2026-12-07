import * as React from "react";
import { cn } from "@/lib/utils";

export const Input = React.forwardRef<HTMLInputElement, React.InputHTMLAttributes<HTMLInputElement>>(({ className, ...props }, ref) => (
  <input ref={ref} className={cn("h-8 w-full rounded border border-bg-3 bg-bg-0 px-2 text-sm text-slate-100 focus:outline-none focus:ring-1 focus:ring-sky-400", className)} {...props} />
));
Input.displayName = "Input";

export const Textarea = React.forwardRef<HTMLTextAreaElement, React.TextareaHTMLAttributes<HTMLTextAreaElement>>(({ className, ...props }, ref) => (
  <textarea ref={ref} className={cn("w-full rounded border border-bg-3 bg-bg-0 p-2 font-mono text-xs text-slate-100 focus:outline-none focus:ring-1 focus:ring-sky-400", className)} {...props} />
));
Textarea.displayName = "Textarea";
