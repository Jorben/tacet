import { useCallback, useEffect, useMemo, useState } from "react";
import { goTo } from "../../actions/navigation";
import type { View } from "../../domain/types";
import { useAppState } from "../../store";
import { activeTasks, archivedHistory, pendingBatchDot } from "../../store/selectors";
import { Icon, tip } from "../../ui";
import { TaskDrawer } from "./TaskDrawer";

/** Which rail button is lit for each page. */
const SECTION: Record<View, View> = { home: "home", single: "home", batch: "home", history: "home", presets: "presets", plugins: "plugins", settings: "settings" };

interface RailButtonProps {
  target: View;
  icon: string;
  label: string;
  current: View;
  onClick: () => void;
  expanded?: boolean;
  controls?: string;
  children?: React.ReactNode;
}

function RailButton({ target, icon, label, current, onClick, expanded, controls, children }: RailButtonProps) {
  return (
    <button
      type="button"
      onClick={onClick}
      aria-label={label}
      aria-current={current === target ? "page" : undefined}
      aria-expanded={expanded}
      aria-controls={controls}
      {...tip(label)}
    >
      <Icon name={icon} size={19} />
      {children}
    </button>
  );
}

/** Left-hand navigation. “任务” shows a live active-task count badge and toggles the TaskDrawer. */
export function Rail() {
  const view = useAppState((s) => s.view);
  const batch = useAppState((s) => s.batch);
  const single = useAppState((s) => s.single);
  const behind = useAppState((s) => s.behind);
  const history = useAppState((s) => s.history);
  const waiting = useAppState(pendingBatchDot);

  const [drawerOpen, setDrawerOpen] = useState(false);
  const closeDrawer = useCallback(() => setDrawerOpen(false), []);

  // Close the drawer automatically whenever the top-level view changes (navigation or scene switch).
  useEffect(() => {
    setDrawerOpen(false);
  }, [view]);

  const { active, archived } = useMemo(() => {
    const slice = { batch, single, behind, history };
    return { active: activeTasks(slice), archived: archivedHistory(slice) };
  }, [batch, single, behind, history]);

  const cur = SECTION[view];
  const hasAttention = waiting || active.some((t) => t.st === "warn");

  const onTasksClick = () => {
    if (cur !== "home") {
      setDrawerOpen(false);
      goTo("home");
    } else {
      setDrawerOpen((v) => !v);
    }
  };

  const navigate = (target: View) => {
    setDrawerOpen(false);
    goTo(target);
  };

  return (
    <>
      <nav className="rail" id="rail" aria-label="主导航">
        <RailButton
          target="home"
          icon="inbox"
          label="任务"
          current={cur}
          onClick={onTasksClick}
          expanded={cur === "home" ? drawerOpen : undefined}
          controls={drawerOpen ? "taskDrawer" : undefined}
        >
          {active.length > 0 ? (
            <span
              className={hasAttention ? "rail-badge warn" : "rail-badge"}
              aria-label={`进行中与待处理任务 ${active.length} 个`}
            >
              {active.length > 99 ? "99+" : active.length}
            </span>
          ) : (
            waiting && <span className="dotb" />
          )}
        </RailButton>
        <RailButton target="presets" icon="layers" label="方案" current={cur} onClick={() => navigate("presets")} />
        <RailButton target="plugins" icon="puzzle" label="插件" current={cur} onClick={() => navigate("plugins")} />
        <span className="sp" />
        <RailButton target="settings" icon="gear" label="设置" current={cur} onClick={() => navigate("settings")} />
      </nav>
      {drawerOpen && <TaskDrawer active={active} archived={archived} view={view} onClose={closeDrawer} />}
    </>
  );
}
