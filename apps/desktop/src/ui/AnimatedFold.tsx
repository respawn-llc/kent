import { useLayoutEffect, useRef, type ReactNode } from "react";
import { cx } from "./classes";
import { quickSpring } from "./motion";
import "./AnimatedFold.css";

export function AnimatedFold({
  collapsed,
  children,
  footer,
  className,
}: Readonly<{ collapsed: boolean; children: ReactNode; footer: ReactNode; className: string }>) {
  const body = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const element = body.current;
    const parent = element?.parentElement;
    if (!element || !parent) return;
    const measure = () => {
      parent.style.setProperty("--fold-height", `${element.offsetHeight.toString()}px`);
    };
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    return () => {
      observer.disconnect();
    };
  }, []);
  return (
    <div
      className={cx("animated-fold", className)}
      data-collapsed={collapsed}
      style={{ transition: `--fold-progress ${quickSpring}` }}
    >
      <div className="animated-fold-body" ref={body}>
        {children}
      </div>
      {footer}
    </div>
  );
}
