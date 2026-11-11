import { App as AntApp, Button } from 'antd';
import { LogoutOutlined } from '@ant-design/icons';
import { useAuth } from './auth';

/** Always-labelled logout entry so the action stays discoverable in the header. */
export function LogoutButton() {
  const { logout } = useAuth();
  const { message } = AntApp.useApp();
  return <Button className="logout-button" icon={<LogoutOutlined />} aria-label="退出登录" onClick={() => {
    void logout().catch(() => { void message.error('退出失败，请重试'); });
  }}>退出登录</Button>;
}
