import { Card } from "../components/Card";
import { SectionPage } from "../components/SectionPage";
import SettingsBuiltinRolesTab from "./SettingsBuiltinRolesTab";
import SettingsGroupsTab from "./SettingsGroupsTab";
import SettingsIdentityTab from "./SettingsIdentityTab";
import SettingsProvisioningTab from "./SettingsProvisioningTab";
import SettingsUpdateCenterTab from "./SettingsUpdateCenterTab";
import SettingsUsersTab from "./SettingsUsersTab";
import SettingsVersionsTab from "./SettingsVersionsTab";

function Page({ title, description, children, readOnly }: { title: string; description?: string; children: React.ReactNode; readOnly?: boolean }) {
  return <SectionPage title={title} description={description} readOnly={readOnly}><Card>{children}</Card></SectionPage>;
}

export const ProvisioningPage = () => <Page title="Provisioning"><SettingsProvisioningTab /></Page>;
export const VersionsPage = () => <Page title="Versions" readOnly><SettingsVersionsTab /></Page>;
export const IdentityPage = () => <Page title="Identity" readOnly><SettingsIdentityTab /></Page>;
export const UsersPage = () => <Page title="Users"><SettingsUsersTab /></Page>;
export const GroupsPage = () => <Page title="Groups"><SettingsGroupsTab /></Page>;
export const BuiltinRolesPage = () => <Page title="Built-in Roles" readOnly><SettingsBuiltinRolesTab /></Page>;
export const UpdateCenterPage = () => <Page title="Update Center"><SettingsUpdateCenterTab /></Page>;
