import { useEffect, useRef } from "react";
import { NavLink, Outlet, useLocation } from "react-router-dom";
import { NavIcon } from "./NavIcon";
import { usePermissions } from "../hooks/usePermissions";
import { areaItemAllowed, type AreaNavItem } from "../lib/navAreas";
import styles from "./AreaShell.module.css";

interface AreaShellProps {
  items: AreaNavItem[];
  title: string;
}

/** centerActive scrolls the strip so that the active item is in the middle. It does nothing when the items fit. */
function centerActive(nav: HTMLElement | null): void {
  if (!nav || nav.scrollWidth <= nav.clientWidth) return;
  const active = nav.querySelector<HTMLElement>('[aria-current="page"]');
  if (!active) return;
  nav.scrollLeft = Math.max(0, active.offsetLeft - (nav.clientWidth - active.offsetWidth) / 2);
}

export function AreaShell({ items, title }: AreaShellProps) {
  const { data: permissions } = usePermissions();
  const visible = items.filter((item) => areaItemAllowed(item, permissions));
  const navRef = useRef<HTMLElement>(null);
  const { pathname } = useLocation();

  // The strip scrolls sideways. After a route change, keep the active item in view.
  useEffect(() => {
    centerActive(navRef.current);
  }, [pathname, visible.length]);

  // The frame width decides the form of the nav, so the drawer and the sidebar can change it.
  // Each nav resize centers the active item again.
  useEffect(() => {
    const nav = navRef.current;
    if (!nav || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(() => centerActive(nav));
    observer.observe(nav);
    return () => observer.disconnect();
  }, []);

  return (
    <div className={styles.frame}>
      <div className={styles.shell}>
        <nav ref={navRef} className={styles.subNav} aria-label={title}>
          {visible.map((item) => (
            <NavLink
              key={item.to}
              to={item.to}
              end={item.end}
              className={({ isActive }) =>
                `${styles.navItem} ${isActive ? styles.active : ""}`
              }
            >
              <span className={styles.ic}>
                <NavIcon icon={item.icon} />
              </span>
              <span className={styles.navText}>{item.label}</span>
            </NavLink>
          ))}
        </nav>
        <div className={styles.content}>
          <Outlet />
        </div>
      </div>
    </div>
  );
}
