import { ReactNode, useEffect, useRef, useState } from "react";
import { X } from "lucide-react";
import { Button } from "./primitives/button";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "./primitives/sheet";

export function useCompactWorkspace(minimumWidth = 1040) {
  const ref = useRef<HTMLElement>(null);
  const [compact, setCompact] = useState(true);
  useEffect(() => {
    if (!ref.current) return;
    const measure = () => {
      if (ref.current) setCompact(ref.current.getBoundingClientRect().width < minimumWidth);
    };
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(ref.current);
    return () => observer.disconnect();
  }, [minimumWidth]);
  return { ref, compact };
}

// focusCloseOnOpen moves focus to the side panel's Close button when it opens;
// the compact sheet always focuses inside itself. restoreFocus, when given,
// decides where focus goes after the inspector closes in either layout.
export function ResponsiveInspector({ compact, open, onOpenChange, title, children, focusCloseOnOpen = false, restoreFocus }: {
  compact: boolean;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  children: ReactNode;
  focusCloseOnOpen?: boolean;
  restoreFocus?: () => void;
}) {
  const returnFocus = useRef<HTMLElement | null>(null);
  const closeButton = useRef<HTMLButtonElement>(null);
  const wasOpen = useRef(open);
  useEffect(() => {
    if (!compact && open && !wasOpen.current && focusCloseOnOpen) closeButton.current?.focus();
    if (!compact && !open && wasOpen.current) restoreFocus?.();
    wasOpen.current = open;
  }, [compact, open, focusCloseOnOpen, restoreFocus]);
  if (compact) return <Sheet open={open} onOpenChange={onOpenChange}>
    <SheetContent className="contextual-sheet w-[min(440px,calc(100vw-20px))] overflow-auto sm:max-w-none" showCloseButton={false} onOpenAutoFocus={() => {
      returnFocus.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    }} onCloseAutoFocus={(event) => {
      event.preventDefault();
      if (restoreFocus) restoreFocus();
      else if (returnFocus.current?.isConnected) returnFocus.current.focus();
    }}>
      <SheetHeader><div className="inspector-head"><SheetTitle>{title}</SheetTitle><Button variant="ghost" size="icon" aria-label="Close details panel" onClick={() => onOpenChange(false)}><X size={16} /></Button></div><SheetDescription className="sr-only">Details for your current selection.</SheetDescription></SheetHeader>
      <div className="contextual-sheet-body">{children}</div>
    </SheetContent>
  </Sheet>;
  return open ? <aside className="contextual-inspector" aria-label={title}>
    <div className="inspector-head"><h2>{title}</h2><Button ref={closeButton} variant="ghost" size="icon" aria-label="Close details panel" onClick={() => onOpenChange(false)}><X size={16} /></Button></div>
    {children}
  </aside> : null;
}
