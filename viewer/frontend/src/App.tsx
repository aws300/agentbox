import { Shell } from '@/components/layout/Shell';
import { adoptLaunch } from '@/lib/launch';
import { Router } from './router';
import './styles/index.css';

/**
 * The application root. `@solidjs/vite-plugin` generates the client entry round this component
 * and wraps it in `Document.tsx`; there is no mount file and no root div.
 *
 * `Shell` is rendered once, round every route: the bar stays while the page under it changes.
 * `adoptLaunch` takes the document's launch away when the shell is in.
 */
export default function App() {
  return (
    <Router>
      {(props) => {
        adoptLaunch();
        return <Shell>{props.children}</Shell>;
      }}
    </Router>
  );
}
